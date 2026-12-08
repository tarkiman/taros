package gateway

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// testForwarder pretends 127.0.0.1 is the ZeroTier address.
func testForwarder(t *testing.T) *Forwarder {
	t.Helper()
	f, err := NewForwarder(filepath.Join(t.TempDir(), "forwards.yaml"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.zt = func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")} }
	t.Cleanup(f.Close)
	return f
}

func echoServer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return l.Addr().String()
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func roundTrip(c net.Conn) error {
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		return err
	}
	_, err := io.ReadFull(c, make([]byte, 4))
	return err
}

func TestForwarderAllowDenyAndRevoke(t *testing.T) {
	f := testForwarder(t)
	f.checkTarget = func(string, []netip.Prefix) error { return nil } // loopback echo server
	port := freePort(t)
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	set := func(allow ...string) {
		f.mu.Lock()
		f.forwards = []Forward{{Name: "x", Port: port, Target: echoServer(t), Allow: allow}}
		f.sync()
		f.mu.Unlock()
	}

	set("127.0.0.1")
	c, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := roundTrip(c); err != nil {
		t.Fatalf("allowed source: %v", err)
	}
	if st := f.Status()[0]; len(st.Clients) != 1 || st.Error != "" {
		t.Fatalf("status: %+v", st)
	}

	set("10.9.9.9") // revoke while connected
	if err := roundTrip(c); err == nil {
		t.Fatal("open connection survived removal from the allow list")
	}
	denied, err := net.Dial("tcp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer denied.Close()
	if err := roundTrip(denied); err == nil {
		t.Fatal("source not on the allow list got through")
	}
	if st := f.Status()[0]; st.Denied != 1 || st.LastDenied != "127.0.0.1" {
		t.Fatalf("status: %+v", st)
	}
}

func TestForwarderValidationAndPersistence(t *testing.T) {
	f := testForwarder(t)
	f.zt = func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("172.22.1.5/16")} }
	good := Forward{Name: "router", Port: 18080, Target: "192.168.1.1:80", Allow: []string{" 172.22.0.9", "172.22.0.9"}}

	for name, tc := range map[string]struct {
		change func(*Forward)
		want   error
	}{
		"name":              {func(x *Forward) { x.Name = "Bad Name" }, ErrForwardName},
		"port":              {func(x *Forward) { x.Port = 0 }, ErrForwardPort},
		"empty allow":       {func(x *Forward) { x.Allow = nil }, ErrForwardAllow},
		"cidr allow":        {func(x *Forward) { x.Allow = []string{"172.22.0.0/16"} }, ErrForwardAllow},
		"anyone":            {func(x *Forward) { x.Allow = []string{"0.0.0.0"} }, ErrForwardAllow},
		"loopback target":   {func(x *Forward) { x.Target = "127.0.0.1:1984" }, ErrForwardTarget},
		"public target":     {func(x *Forward) { x.Target = "8.8.8.8:53" }, ErrForwardTarget},
		"hostname target":   {func(x *Forward) { x.Target = "router.lan:80" }, ErrForwardTarget},
		"zerotier target":   {func(x *Forward) { x.Target = "172.22.9.9:22" }, ErrForwardTarget},
		"link-local target": {func(x *Forward) { x.Target = "169.254.169.254:80" }, ErrForwardTarget},
	} {
		bad := good
		tc.change(&bad)
		if err := f.Put(bad); !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}

	if err := f.Put(good); err != nil {
		t.Fatal(err)
	}
	if err := f.Put(Forward{Name: "other", Port: 18080, Target: "192.168.1.2:80", Allow: good.Allow}); !errors.Is(err, ErrForwardPort) {
		t.Fatalf("duplicate port: %v", err)
	}
	reloaded, err := NewForwarder(f.path, f.log)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reloaded.Get("router")
	if !ok || len(got.Allow) != 1 || got.Allow[0] != "172.22.0.9" {
		t.Fatalf("reloaded: %+v %v", got, ok)
	}
	if err := f.Delete("router"); err != nil {
		t.Fatal(err)
	}
	if err := f.Delete("router"); !errors.Is(err, ErrForwardNotFound) {
		t.Fatalf("delete twice: %v", err)
	}
}
