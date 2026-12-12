package dashboard

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDashboardServesOnlyReadOnlyAssets(t *testing.T) {
	handler := Handler()
	for _, tc := range []struct {
		method, path string
		status       int
		mediaType    string
	}{
		{"GET", "/", http.StatusOK, "text/html"},
		{"GET", "/style.css", http.StatusOK, "text/css"},
		{"GET", "/app.js", http.StatusOK, "javascript"},
		{"GET", "/api/overview", http.StatusNotFound, ""},
		{"GET", "/dashboard.go", http.StatusNotFound, ""},
		{"POST", "/", http.StatusMethodNotAllowed, ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d", w.Code, tc.status)
			}
			if tc.status != http.StatusOK {
				return
			}
			if media := w.Header().Get("Content-Type"); !strings.Contains(media, tc.mediaType) || w.Body.Len() == 0 {
				t.Fatalf("expected %s asset, got %q with %d bytes", tc.mediaType, media, w.Body.Len())
			}
			if policy := w.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "default-src 'self'") {
				t.Errorf("missing same-origin policy: %q", policy)
			}
		})
	}
}
