package gateway

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// describe sends one RTSP DESCRIBE and returns the status code (0 = no answer).
func describe(addr, stream, login string) int {
	c, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		return 0
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	auth := ""
	if login != "" {
		auth = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(login)) + "\r\n"
	}
	fmt.Fprintf(c, "DESCRIBE rtsp://%s/%s RTSP/1.0\r\nCSeq: 1\r\nAccept: application/sdp\r\n%s\r\n", addr, stream, auth)
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return 0
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return 0
	}
	code, _ := strconv.Atoi(fields[1])
	return code
}

// Needs a throwaway host-network go2rtc (never a real gateway's: it is reconfigured and
// restarted), with rtsp login nvr:secret and a stream "cam1", plus ZeroTier and docker0
// on this machine:
//
//	TAROS_TEST_PROTECT_GO2RTC=http://127.0.0.1:11985 TAROS_TEST_PROTECT_PORT=18554
func TestProtectRealGo2rtc(t *testing.T) {
	url, port := os.Getenv("TAROS_TEST_PROTECT_GO2RTC"), os.Getenv("TAROS_TEST_PROTECT_PORT")
	if url == "" || port == "" {
		t.Skip("set TAROS_TEST_PROTECT_GO2RTC and TAROS_TEST_PROTECT_PORT")
	}
	ctx := context.Background()
	f, err := NewForwarder(filepath.Join(t.TempDir(), "forwards.yaml"), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zt := f.zt()
	bridge := interfacePrefixes("docker0")
	if len(zt) == 0 || len(bridge) == 0 {
		t.Skip("needs ZeroTier and docker0")
	}
	ztIP := zt[0].Addr().String()
	viaZT := net.JoinHostPort(ztIP, port)
	private := net.JoinHostPort(bridge[0].Addr().String(), port)
	loopback := net.JoinHostPort("127.0.0.1", port)
	p := NewProtector(NewAdmin(url), f)

	before, err := p.Admin.rawConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	st, err := p.State(ctx)
	if err != nil || st.Protected || st.Blocker != "" {
		t.Fatalf("start state: %+v %v", st, err)
	}

	// This machine's own ZeroTier address is the source when dialling itself.
	if err := p.Protect(ctx, []string{ztIP}); err != nil {
		t.Fatal(err)
	}
	if st, _ := p.State(ctx); !st.Protected || st.Listen != private {
		t.Fatalf("protected state: %+v", st)
	}
	if got := describe(viaZT, "cam1", "nvr:secret"); got != 200 {
		t.Errorf("allowed source with the right login: %d, want 200", got)
	}
	// The reason for not using loopback: the password must still be asked.
	if got := describe(viaZT, "cam1", ""); got != 401 {
		t.Errorf("allowed source without login: %d, want 401", got)
	}
	if got := describe(viaZT, "cam1", "nvr:wrong"); got != 401 {
		t.Errorf("allowed source with a wrong login: %d, want 401", got)
	}
	if dials(loopback) {
		t.Error("RTSP still answers on loopback")
	}

	// Updating the allow list must not need go2rtc to change.
	if err := p.Protect(ctx, []string{"10.255.255.1"}); err != nil {
		t.Fatal(err)
	}
	if got := describe(viaZT, "cam1", "nvr:secret"); got != 0 {
		t.Errorf("source removed from the list still answered: %d", got)
	}

	if err := p.Unprotect(ctx); err != nil {
		t.Fatal(err)
	}
	if !p.waitFor(ctx, func() bool { return describe(loopback, "cam1", "") == 200 }) {
		t.Error("not open again after Unprotect")
	}
	if got := describe(viaZT, "cam1", "nvr:secret"); got != 200 {
		t.Errorf("ZeroTier access after Unprotect: %d", got)
	}

	// go2rtc never reaching the private address must restore the old setting.
	taken, err := net.Listen("tcp4", private)
	if err == nil {
		taken.Close()
		t.Fatal("expected go2rtc to hold the port")
	}
	other := NewProtector(p.Admin, f)
	other.wait = 6 * time.Second
	other.bridge = func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("10.254.254.254/32")} } // not on this host
	if err := other.Protect(ctx, []string{ztIP}); !errors.Is(err, ErrProtectFailed) {
		t.Fatalf("unbindable address: %v", err)
	}
	if _, ok := f.Get(RTSPForward); ok {
		t.Error("forward left behind after rollback")
	}
	if !p.waitFor(ctx, func() bool { return describe(loopback, "cam1", "") == 200 }) {
		t.Error("go2rtc not restored after rollback")
	}
	after, err := p.Admin.rawConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("go2rtc.yaml before:\n%s\nafter:\n%s", before, after)
}

func TestProtectBlockers(t *testing.T) {
	f := testForwarder(t)
	p := NewProtector(NewAdmin("http://127.0.0.1:1984"), f)
	p.bridge = func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("172.17.0.1/16")} }
	c := &rawConfig{}
	c.RTSP.Username, c.RTSP.Password = "nvr", "secret"
	c.Streams = map[string]any{"cam1": "rtsp://192.168.1.3/x"}

	if got, err := p.check(c); err != nil || got != "172.17.0.1" {
		t.Fatalf("ok case: %q %v", got, err)
	}
	c.Streams["tc"] = []any{"ffmpeg:cam1#video=h264"}
	if _, err := p.check(c); !errors.Is(err, ErrLocalSources) {
		t.Errorf("ffmpeg source: %v", err)
	}
	c.RTSP.Password = ""
	if _, err := p.check(c); !errors.Is(err, ErrNoRTSPLogin) {
		t.Errorf("no password: %v", err)
	}
	p.bridge = func() []netip.Prefix { return nil }
	if _, err := p.check(c); !errors.Is(err, ErrNoBridge) {
		t.Errorf("no docker0: %v", err)
	}
	p.Admin = NewAdmin("http://192.168.1.9:1984")
	if _, err := p.check(c); !errors.Is(err, ErrRemoteGo2rtc) {
		t.Errorf("remote go2rtc: %v", err)
	}
}
