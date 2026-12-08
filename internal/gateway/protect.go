package gateway

// Protecting the relay: go2rtc's RTSP server moves from every address to a private,
// non-loopback one, and the ZeroTier side reaches it only through an allow-listed
// forward. It must not be loopback: go2rtc asks no RTSP password from loopback clients,
// which would leave the allow list as the only protection.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

var (
	ErrNoBridge      = errors.New("no docker0 address")
	ErrNoZeroTier    = errors.New("no ZeroTier address")
	ErrNoRTSPLogin   = errors.New("go2rtc RTSP has no username and password")
	ErrRemoteGo2rtc  = errors.New("go2rtc is not on this machine")
	ErrLocalSources  = errors.New("sources that publish back through 127.0.0.1")
	ErrProtectFailed = errors.New("relay did not come back on the private address; previous setting restored")
)

// Protector switches the go2rtc relay between open and protected.
type Protector struct {
	Admin     *Admin
	Forwarder *Forwarder

	// Replaced in tests.
	bridge func() []netip.Prefix
	wait   time.Duration
}

func NewProtector(a *Admin, f *Forwarder) *Protector {
	return &Protector{Admin: a, Forwarder: f, bridge: func() []netip.Prefix { return interfacePrefixes("docker0") }, wait: 20 * time.Second}
}

// AccessState describes the relay's exposure.
type AccessState struct {
	Protected bool   `json:"protected"`
	Listen    string `json:"rtspListen"`
	// Blocker says why Protect would refuse: remote_go2rtc, no_zerotier, no_bridge,
	// no_login, local_sources.
	Blocker string `json:"blocker,omitempty"`
}

// State reads go2rtc's configuration and reports whether the relay is protected.
func (p *Protector) State(ctx context.Context) (AccessState, error) {
	c, err := p.Admin.config(ctx)
	if err != nil {
		return AccessState{}, err
	}
	st := AccessState{Listen: c.RTSP.Listen}
	_, hasForward := p.Forwarder.Get(RTSPForward)
	host, _, _ := net.SplitHostPort(c.RTSP.Listen)
	ip, err := netip.ParseAddr(host)
	st.Protected = hasForward && err == nil && ip.IsPrivate()
	if !st.Protected {
		if _, err := p.check(c); err != nil {
			st.Blocker = blockerCode(err)
		}
	}
	return st, nil
}

func blockerCode(err error) string {
	switch {
	case errors.Is(err, ErrRemoteGo2rtc):
		return "remote_go2rtc"
	case errors.Is(err, ErrNoZeroTier):
		return "no_zerotier"
	case errors.Is(err, ErrNoBridge):
		return "no_bridge"
	case errors.Is(err, ErrNoRTSPLogin):
		return "no_login"
	default:
		return "local_sources"
	}
}

// check returns the private address to move to, or why the relay can't be protected.
func (p *Protector) check(c *rawConfig) (string, error) {
	u := strings.TrimPrefix(strings.TrimPrefix(p.Admin.base, "http://"), "https://")
	host, _, err := net.SplitHostPort(u)
	if ip, e := netip.ParseAddr(host); err != nil || (host != "localhost" && (e != nil || !ip.IsLoopback())) {
		return "", ErrRemoteGo2rtc
	}
	if len(p.Forwarder.zt()) == 0 {
		return "", ErrNoZeroTier
	}
	br := p.bridge()
	if len(br) == 0 {
		return "", ErrNoBridge
	}
	if c.RTSP.Username == "" || c.RTSP.Password == "" {
		return "", ErrNoRTSPLogin
	}
	var local []string
	for name, srcs := range parseSources(c.Streams) {
		for _, s := range srcs {
			scheme, _, _ := strings.Cut(s, ":")
			if scheme == "ffmpeg" || scheme == "exec" {
				local = append(local, name)
				break
			}
		}
	}
	if len(local) > 0 {
		return "", fmt.Errorf("%w: %s", ErrLocalSources, strings.Join(local, ", "))
	}
	return br[0].Addr().String(), nil
}

// Protect moves go2rtc's RTSP server to the private address and opens the forward for
// the allowed sources. When already protected it only updates the allow list. If go2rtc
// does not come up on the new address, the previous configuration is restored.
func (p *Protector) Protect(ctx context.Context, allow []string) error {
	allow, err := normaliseAllow(allow)
	if err != nil {
		return err
	}
	st, err := p.State(ctx)
	if err != nil {
		return err
	}
	if st.Protected {
		fw, _ := p.Forwarder.Get(RTSPForward)
		fw.Allow = allow
		return p.Forwarder.Put(fw)
	}

	adminMu.Lock()
	defer adminMu.Unlock()
	original, err := p.Admin.rawConfig(ctx)
	if err != nil {
		return err
	}
	c, err := p.Admin.config(ctx)
	if err != nil {
		return err
	}
	bridge, err := p.check(c)
	if err != nil {
		return err
	}
	port := rtspPort(c.RTSP.Listen)
	target := net.JoinHostPort(bridge, strconv.Itoa(port))
	changed, err := setRTSPValues(original, map[string]string{"listen": target})
	if err != nil {
		return err
	}
	if err := p.Forwarder.Put(Forward{Name: RTSPForward, Port: port, Target: target, Allow: allow}); err != nil {
		return err
	}
	// From here a failure must undo both changes, even if the browser went away.
	ctx = context.WithoutCancel(ctx)
	err = p.apply(ctx, changed)
	// Order matters: the forward can only bind once the old go2rtc has let go of
	// every address, so the dial after it reaches the new one.
	if err == nil && !p.waitFor(ctx, func() bool { return p.forwardUp() && dials(target) }) {
		err = ErrProtectFailed
	}
	if err != nil {
		_ = p.Forwarder.Delete(RTSPForward)
		if rerr := p.apply(ctx, original); rerr != nil {
			return fmt.Errorf("%w (restoring go2rtc.yaml also failed: %v)", err, rerr)
		}
		return err
	}
	return nil
}

// Unprotect puts go2rtc's RTSP server back on every address and removes the forward.
func (p *Protector) Unprotect(ctx context.Context) error {
	adminMu.Lock()
	defer adminMu.Unlock()
	raw, err := p.Admin.rawConfig(ctx)
	if err != nil {
		return err
	}
	c, err := p.Admin.config(ctx)
	if err != nil {
		return err
	}
	changed, err := setRTSPValues(raw, map[string]string{"listen": ":" + strconv.Itoa(rtspPort(c.RTSP.Listen))})
	if err != nil {
		return err
	}
	// The forward holds the port on the ZeroTier address: free it before go2rtc
	// binds every address again.
	if err := p.Forwarder.Delete(RTSPForward); err != nil && !errors.Is(err, ErrForwardNotFound) {
		return err
	}
	return p.apply(context.WithoutCancel(ctx), changed)
}

// apply writes go2rtc.yaml and restarts go2rtc.
func (p *Protector) apply(ctx context.Context, config []byte) error {
	// A restart just before may still be in progress.
	var err error
	if !p.waitFor(ctx, func() bool { err = p.Admin.do(ctx, http.MethodPost, "/api/config", config); return err == nil }) {
		return err
	}
	return p.Admin.do(ctx, http.MethodPost, "/api/restart", nil)
}

func (p *Protector) forwardUp() bool {
	p.Forwarder.Sync()
	for _, s := range p.Forwarder.Status() {
		if s.Name == RTSPForward {
			return s.Error == "" && len(s.Listening) > 0
		}
	}
	return false
}

func (p *Protector) waitFor(ctx context.Context, ok func() bool) bool {
	deadline := time.Now().Add(p.wait)
	for {
		// The pause comes first: right after a restart request the old process
		// may still answer.
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(700*time.Millisecond, p.wait/4)):
		}
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

func dials(addr string) bool {
	c, err := net.DialTimeout("tcp4", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}
