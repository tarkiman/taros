package web

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tarkiman/taros/internal/auth"
	"github.com/tarkiman/taros/internal/gateway"
)

func TestGatewayAccessHandlers(t *testing.T) {
	dir := t.TempDir()
	credPath := filepath.Join(dir, "credentials.yaml")
	if err := auth.SaveCredentials(credPath, "alice", "alice-password-1"); err != nil {
		t.Fatal(err)
	}
	creds, _ := auth.LoadCredentials(credPath)
	f, err := gateway.NewForwarder(filepath.Join(dir, "forwards.yaml"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := NewServer(Deps{Creds: creds, Sessions: auth.NewSessionStore(time.Hour), Gateway: gateway.New(gateway.Config{}, slog.Default()), Forwarder: f})

	call := func(h http.HandlerFunc, name, body string) int {
		req := httptest.NewRequest("POST", "/x", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), sessionCtxKey{}, &auth.Session{Username: "alice"}))
		req.SetPathValue("name", name)
		w := httptest.NewRecorder()
		h(w, req)
		return w.Code
	}
	const ok = `{"port":18080,"target":"192.168.1.1:80","allow":["172.22.0.9"],"password":"alice-password-1"}`
	wrong := strings.Replace(ok, "alice-password-1", "nope", 1)

	if got := call(s.handleGatewayForwardPut, "router", wrong); got != http.StatusForbidden || len(f.Status()) != 0 {
		t.Fatalf("wrong password: %d, %d forwards", got, len(f.Status()))
	}
	if got := call(s.handleGatewayForwardPut, "rtsp", ok); got != http.StatusBadRequest {
		t.Errorf("reserved name: %d", got)
	}
	if got := call(s.handleGatewayForwardPut, "router", ok); got != http.StatusOK {
		t.Fatalf("create: %d", got)
	}
	// Turning the gateway off would silently stop the forward.
	if got := call(s.handleSettingsGatewaySave, "", `{"enabled":false,"go2rtcUrl":"http://127.0.0.1:1984","pollSeconds":10,"password":"alice-password-1"}`); got != http.StatusConflict {
		t.Errorf("disable with forwards: %d", got)
	}
	if got := call(s.handleGatewayForwardDelete, "router", wrong); got != http.StatusForbidden || len(f.Status()) != 1 {
		t.Errorf("delete with wrong password: %d", got)
	}
	if got := call(s.handleGatewayForwardDelete, "router", ok); got != http.StatusNoContent {
		t.Errorf("delete: %d", got)
	}
}
