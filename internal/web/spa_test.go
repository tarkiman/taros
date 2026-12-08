package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The PWA files must be reachable without a session and must not fall through
// to a 404, which would silently make the app uninstallable.
func TestPWAFilesArePublic(t *testing.T) {
	h := NewServer(Deps{}).Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}

	for path, contentType := range map[string]string{
		"/manifest.webmanifest": "application/manifest+json",
		"/sw.js":                "text/javascript",
		"/offline.html":         "text/html",
	} {
		rec := get(path)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), contentType) {
			t.Errorf("%s: status %d, content type %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
	}

	var manifest struct {
		Icons []struct{ Src string }
	}
	if err := json.Unmarshal(get("/manifest.webmanifest").Body.Bytes(), &manifest); err != nil || len(manifest.Icons) == 0 {
		t.Fatalf("manifest: %v, %d icons", err, len(manifest.Icons))
	}
	for _, icon := range manifest.Icons {
		if rec := get(icon.Src); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
			t.Errorf("%s: status %d", icon.Src, rec.Code)
		}
	}
}
