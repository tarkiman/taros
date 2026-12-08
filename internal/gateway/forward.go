package gateway

// Access control (stage 3 of docs/04-features.md §4.18): TCP forwards that listen only on
// the gateway's ZeroTier address and accept only listed source addresses. They put the
// go2rtc RTSP port, and other devices on the site's LAN, within reach of the central side
// without exposing them to every ZeroTier member.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// RTSPForward is the name of the forward that carries the protected go2rtc relay. It is
// managed by Protect/Unprotect only.
const RTSPForward = "rtsp"

const (
	maxForwards   = 32
	maxAllow      = 16
	maxForwardCon = 64
)

// Forward is one configured TCP forward.
type Forward struct {
	Name   string   `yaml:"name" json:"name"`
	Port   int      `yaml:"port" json:"port"`     // on the ZeroTier address
	Target string   `yaml:"target" json:"target"` // private IPv4:port
	Allow  []string `yaml:"allow" json:"allow"`   // source IPv4 addresses
}

// ForwardStatus is a forward plus what it is doing right now.
type ForwardStatus struct {
	Forward
	Listening  []string `json:"listening"`
	Error      string   `json:"error,omitempty"` // no_zerotier, or why listening failed
	Clients    []string `json:"clients"`         // source address of each open connection
	Denied     int      `json:"denied"`
	LastDenied string   `json:"lastDenied,omitempty"`
}

var (
	ErrForwardName     = errors.New("invalid forward name")
	ErrForwardPort     = errors.New("invalid or duplicate port")
	ErrForwardTarget   = errors.New("target must be a private IPv4 address outside ZeroTier")
	ErrForwardAllow    = errors.New("allow list needs 1-16 IPv4 addresses")
	ErrForwardNotFound = errors.New("forward not found")
	ErrForwardLimit    = errors.New("too many forwards")
)

// Forwarder runs the configured forwards. It re-checks the ZeroTier addresses on a
// ticker, so a link that comes up after TarOS (or changes address) is picked up.
type Forwarder struct {
	path string
	log  *slog.Logger
	// Replaced in tests: the ZeroTier interface prefixes and the dial-time check.
	zt          func() []netip.Prefix
	checkTarget func(string, []netip.Prefix) error

	mu       sync.Mutex
	forwards []Forward
	running  map[string]*runningForward
	closed   bool
}

type runningForward struct {
	cfg       Forward
	listeners map[string]net.Listener // by listen address
	conns     map[net.Conn]string     // inbound conn -> source address
	err       string
	denied    int
	lastDeny  string
}

// NewForwarder loads the forwards file (a missing file means none).
func NewForwarder(path string, log *slog.Logger) (*Forwarder, error) {
	f := &Forwarder{path: path, log: log, zt: zeroTierPrefixes, checkTarget: checkTarget, running: map[string]*runningForward{}}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	var file struct {
		Forwards []Forward `yaml:"forwards"`
	}
	if err := yaml.Unmarshal(b, &file); err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	f.forwards = file.Forwards
	return f, nil
}

// zeroTierPrefixes lists the IPv4 addresses of the zt* interfaces.
func zeroTierPrefixes() []netip.Prefix { return interfacePrefixes("zt") }

func interfacePrefixes(namePrefix string) []netip.Prefix {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []netip.Prefix
	for _, i := range ifaces {
		if !strings.HasPrefix(i.Name, namePrefix) {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err == nil && p.Addr().Is4() {
				out = append(out, p)
			}
		}
	}
	return out
}

// Run keeps the listeners in step with the configuration until ctx is cancelled.
func (f *Forwarder) Run(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		f.Sync()
		select {
		case <-ctx.Done():
			f.Close()
			return
		case <-t.C:
		}
	}
}

// Close stops every listener and connection.
func (f *Forwarder) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for name := range f.running {
		f.stop(name)
	}
}

// Sync applies the configuration now: opens missing listeners, drops stale ones.
func (f *Forwarder) Sync() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sync()
}

func (f *Forwarder) sync() {
	if f.closed {
		return
	}
	prefixes := f.zt()
	wanted := map[string]bool{}
	for _, cfg := range f.forwards {
		wanted[cfg.Name] = true
		r := f.running[cfg.Name]
		// Any change drops open connections too, so removing an address from the
		// allow list takes effect at once.
		if r != nil && !sameForward(r.cfg, cfg) {
			f.stop(cfg.Name)
			r = nil
		}
		if r == nil {
			r = &runningForward{cfg: cfg, listeners: map[string]net.Listener{}, conns: map[net.Conn]string{}}
			f.running[cfg.Name] = r
		}
		want := map[string]bool{}
		for _, p := range prefixes {
			want[net.JoinHostPort(p.Addr().String(), strconv.Itoa(cfg.Port))] = true
		}
		for addr, l := range r.listeners {
			if !want[addr] {
				l.Close()
				delete(r.listeners, addr)
			}
		}
		r.err = ""
		if len(want) == 0 {
			r.err = "no_zerotier"
		}
		for addr := range want {
			if r.listeners[addr] != nil {
				continue
			}
			l, err := net.Listen("tcp4", addr)
			if err != nil {
				r.err = err.Error()
				continue
			}
			r.listeners[addr] = l
			f.log.Info("gateway: penerus aktif", "name", cfg.Name, "listen", addr, "target", cfg.Target)
			go f.accept(r, l)
		}
	}
	for name := range f.running {
		if !wanted[name] {
			f.stop(name)
		}
	}
}

func sameForward(a, b Forward) bool {
	return a.Port == b.Port && a.Target == b.Target && slices.Equal(a.Allow, b.Allow)
}

func (f *Forwarder) stop(name string) {
	r := f.running[name]
	if r == nil {
		return
	}
	for _, l := range r.listeners {
		l.Close()
	}
	for c := range r.conns {
		c.Close()
	}
	delete(f.running, name)
}

func (f *Forwarder) accept(r *runningForward, l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(200 * time.Millisecond) // e.g. out of file descriptors
			continue
		}
		src, _, _ := net.SplitHostPort(c.RemoteAddr().String())

		f.mu.Lock()
		current := f.running[r.cfg.Name] == r
		allowed := current && slices.Contains(r.cfg.Allow, src) && len(r.conns) < maxForwardCon
		if allowed {
			r.conns[c] = src
		} else if current {
			r.denied++
			if r.lastDeny != src {
				f.log.Warn("gateway: koneksi ditolak", "name", r.cfg.Name, "source", src)
			}
			r.lastDeny = src
		}
		f.mu.Unlock()

		if !allowed {
			c.Close()
			continue
		}
		go f.pipe(r, c)
	}
}

func (f *Forwarder) pipe(r *runningForward, in net.Conn) {
	defer func() {
		in.Close()
		f.mu.Lock()
		delete(r.conns, in)
		f.mu.Unlock()
	}()
	// Checked at dial time as well: a ZeroTier subnet may have changed since saving.
	if err := f.checkTarget(r.cfg.Target, f.zt()); err != nil {
		return
	}
	out, err := net.DialTimeout("tcp4", r.cfg.Target, 5*time.Second)
	if err != nil {
		return
	}
	defer out.Close()
	done := make(chan struct{}, 2)
	half := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if tc, ok := dst.(*net.TCPConn); ok && err == nil {
			tc.CloseWrite() // clean EOF: let the other direction finish
		} else {
			in.Close()
			out.Close()
		}
		done <- struct{}{}
	}
	go half(out, in)
	go half(in, out)
	<-done
	<-done
}

func checkTarget(target string, zt []netip.Prefix) error {
	ap, err := netip.ParseAddrPort(target)
	if err != nil || ap.Port() == 0 || !ap.Addr().Is4() || !ap.Addr().IsPrivate() {
		return ErrForwardTarget // IsPrivate excludes loopback, link-local and 0.0.0.0
	}
	for _, p := range zt {
		if p.Masked().Contains(ap.Addr()) {
			return ErrForwardTarget // would turn this box into a hop to other members
		}
	}
	return nil
}

func normaliseAllow(allow []string) ([]string, error) {
	var out []string
	for _, a := range allow {
		ip, err := netip.ParseAddr(strings.TrimSpace(a))
		if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLoopback() {
			return nil, ErrForwardAllow
		}
		out = append(out, ip.String())
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) == 0 || len(out) > maxAllow {
		return nil, ErrForwardAllow
	}
	return out, nil
}

// Put validates and adds or replaces a forward, saves the file and applies it.
func (f *Forwarder) Put(fw Forward) error {
	if !streamNameRe.MatchString(fw.Name) {
		return ErrForwardName
	}
	if fw.Port < 1 || fw.Port > 65535 {
		return ErrForwardPort
	}
	allow, err := normaliseAllow(fw.Allow)
	if err != nil {
		return err
	}
	fw.Allow = allow
	if err := checkTarget(fw.Target, f.zt()); err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	next := slices.Clone(f.forwards)
	at := -1
	for i, other := range next {
		switch {
		case other.Name == fw.Name:
			at = i
		case other.Port == fw.Port:
			return ErrForwardPort
		}
	}
	if at >= 0 {
		next[at] = fw
	} else if len(next) >= maxForwards {
		return ErrForwardLimit
	} else {
		next = append(next, fw)
	}
	return f.save(next)
}

// Delete removes a forward and closes its connections.
func (f *Forwarder) Delete(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	next := slices.DeleteFunc(slices.Clone(f.forwards), func(x Forward) bool { return x.Name == name })
	if len(next) == len(f.forwards) {
		return ErrForwardNotFound
	}
	return f.save(next)
}

func (f *Forwarder) save(next []Forward) error {
	b, err := yaml.Marshal(map[string]any{"forwards": next})
	if err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(f.path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, f.path); err != nil {
		return err
	}
	f.forwards = next
	f.sync()
	return nil
}

// Get returns one configured forward.
func (f *Forwarder) Get(name string) (Forward, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fw := range f.forwards {
		if fw.Name == name {
			return fw, true
		}
	}
	return Forward{}, false
}

// Status lists every forward with its live state, by name.
func (f *Forwarder) Status() []ForwardStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []ForwardStatus{}
	for _, fw := range f.forwards {
		st := ForwardStatus{Forward: fw, Listening: []string{}, Clients: []string{}}
		if r := f.running[fw.Name]; r != nil {
			for addr := range r.listeners {
				st.Listening = append(st.Listening, addr)
			}
			for _, src := range r.conns {
				st.Clients = append(st.Clients, src)
			}
			sort.Strings(st.Listening)
			sort.Strings(st.Clients)
			st.Error, st.Denied, st.LastDenied = r.err, r.denied, r.lastDeny
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
