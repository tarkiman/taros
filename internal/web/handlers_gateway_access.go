package web

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/tarkiman/taros/internal/apierr"
	"github.com/tarkiman/taros/internal/gateway"
)

// Gateway stage 3 (docs/04-features.md §4.18): who may reach the site. Every change
// here opens or closes a network path into the site's LAN, so each one re-confirms the
// dashboard password.

type gatewayAccessResponse struct {
	gateway.AccessState
	// Go2rtcError is set when go2rtc can't be read; forwards still work then.
	Go2rtcError string                  `json:"go2rtcError,omitempty"`
	ZeroTierIP  string                  `json:"zerotierIp,omitempty"`
	Forwards    []gateway.ForwardStatus `json:"forwards"`
	// SuggestedAllow are the central hosts configured by IP.
	SuggestedAllow []string `json:"suggestedAllow"`
}

func (s *Server) forwarder(w http.ResponseWriter) *gateway.Forwarder {
	if s.deps.Gateway == nil || s.deps.Forwarder == nil {
		writeJSONError(w, http.StatusConflict, apierr.GatewayDisabled, "gerbang lokasi belum diaktifkan", nil)
		return nil
	}
	return s.deps.Forwarder
}

func (s *Server) handleGatewayAccess(w http.ResponseWriter, r *http.Request) {
	f := s.forwarder(w)
	if f == nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	out := gatewayAccessResponse{ZeroTierIP: s.deps.Gateway.ZeroTierIP(), Forwards: f.Status(), SuggestedAllow: []string{}}
	st, err := gateway.NewProtector(gateway.NewAdmin(s.deps.Gateway.Go2rtcURL()), f).State(ctx)
	if err != nil {
		out.Go2rtcError = err.Error()
	}
	out.AccessState = st
	for _, c := range s.deps.Gateway.Snapshot().Central {
		if host, _, err := net.SplitHostPort(c.Addr); err == nil && net.ParseIP(host).To4() != nil {
			out.SuggestedAllow = append(out.SuggestedAllow, host)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type gatewayAccessRequest struct {
	Port     int      `json:"port"`
	Target   string   `json:"target"`
	Allow    []string `json:"allow"`
	Password string   `json:"password"`
}

// accessRequest decodes the body and checks the dashboard password.
func (s *Server) accessRequest(w http.ResponseWriter, r *http.Request) (req gatewayAccessRequest, ok bool) {
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, apierr.InvalidRequest, "body tidak valid", nil)
		return req, false
	}
	if !s.deps.Creds.Verify(sessionFromContext(r.Context()).Username, req.Password) {
		writeJSONError(w, http.StatusForbidden, apierr.WrongPassword, "password salah", nil)
		return req, false
	}
	return req, true
}

func writeAccessError(w http.ResponseWriter, err error) {
	for _, e := range []struct {
		err    error
		status int
		code   string
	}{
		{gateway.ErrForwardName, http.StatusBadRequest, apierr.GatewayForwardName},
		{gateway.ErrForwardPort, http.StatusBadRequest, apierr.GatewayForwardPort},
		{gateway.ErrForwardTarget, http.StatusBadRequest, apierr.GatewayForwardTarget},
		{gateway.ErrForwardAllow, http.StatusBadRequest, apierr.GatewayForwardAllow},
		{gateway.ErrForwardLimit, http.StatusConflict, apierr.GatewayForwardLimit},
		{gateway.ErrForwardNotFound, http.StatusNotFound, apierr.GatewayForwardNotFound},
		{gateway.ErrProtectFailed, http.StatusBadGateway, apierr.GatewayProtectFailed},
		{gateway.ErrRemoteGo2rtc, http.StatusConflict, apierr.GatewayProtectBlocked},
		{gateway.ErrNoZeroTier, http.StatusConflict, apierr.GatewayProtectBlocked},
		{gateway.ErrNoBridge, http.StatusConflict, apierr.GatewayProtectBlocked},
		{gateway.ErrNoRTSPLogin, http.StatusConflict, apierr.GatewayProtectBlocked},
		{gateway.ErrLocalSources, http.StatusConflict, apierr.GatewayProtectBlocked},
	} {
		if errors.Is(err, e.err) {
			writeJSONError(w, e.status, e.code, err.Error(), map[string]any{"detail": err.Error()})
			return
		}
	}
	writeGo2rtcError(w, err)
}

func (s *Server) handleGatewayForwardPut(w http.ResponseWriter, r *http.Request) {
	f := s.forwarder(w)
	if f == nil {
		return
	}
	name := r.PathValue("name")
	req, ok := s.accessRequest(w, r)
	if !ok {
		return
	}
	if name == gateway.RTSPForward {
		writeAccessError(w, gateway.ErrForwardName) // managed by protect/unprotect
		return
	}
	fw := gateway.Forward{Name: name, Port: req.Port, Target: strings.TrimSpace(req.Target), Allow: req.Allow}
	if err := f.Put(fw); err != nil {
		writeAccessError(w, err)
		return
	}
	slog.Info("gateway: penerus disimpan", "name", name, "port", fw.Port, "target", fw.Target, "allow", fw.Allow, "username", sessionFromContext(r.Context()).Username)
	writeJSON(w, http.StatusOK, map[string]string{"name": name})
}

func (s *Server) handleGatewayForwardDelete(w http.ResponseWriter, r *http.Request) {
	f := s.forwarder(w)
	if f == nil {
		return
	}
	name := r.PathValue("name")
	if _, ok := s.accessRequest(w, r); !ok {
		return
	}
	if name == gateway.RTSPForward {
		writeAccessError(w, gateway.ErrForwardName)
		return
	}
	if err := f.Delete(name); err != nil {
		writeAccessError(w, err)
		return
	}
	slog.Info("gateway: penerus dihapus", "name", name, "username", sessionFromContext(r.Context()).Username)
	w.WriteHeader(http.StatusNoContent)
}

// handleGatewayProtect protects the relay (or updates its allow list), and
// handleGatewayUnprotect undoes it. Both restart go2rtc when the state changes.
func (s *Server) handleGatewayProtect(w http.ResponseWriter, r *http.Request) {
	s.changeProtection(w, r, true)
}

func (s *Server) handleGatewayUnprotect(w http.ResponseWriter, r *http.Request) {
	s.changeProtection(w, r, false)
}

func (s *Server) changeProtection(w http.ResponseWriter, r *http.Request, protect bool) {
	f := s.forwarder(w)
	if f == nil {
		return
	}
	req, ok := s.accessRequest(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	p := gateway.NewProtector(gateway.NewAdmin(s.deps.Gateway.Go2rtcURL()), f)
	var err error
	if protect {
		err = p.Protect(ctx, req.Allow)
	} else {
		err = p.Unprotect(ctx)
	}
	if err != nil {
		writeAccessError(w, err)
		return
	}
	slog.Info("gateway: perlindungan relay diubah", "protected", protect, "allow", req.Allow, "username", sessionFromContext(r.Context()).Username)
	writeJSON(w, http.StatusOK, map[string]bool{"protected": protect})
}
