package dashboard

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// The page has to find every file it names, also in a clean checkout.
func TestServesTheBuiltPages(t *testing.T) {
	get := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		Handler().ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	page := get("GET", "/")
	if page.Code != http.StatusOK || page.Header().Get("Cache-Control") != "no-cache" ||
		!strings.Contains(page.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("%d %v", page.Code, page.Header())
	}
	files := regexp.MustCompile(`(?:src|href)="(/[^"]+)"`).FindAllStringSubmatch(page.Body.String(), -1)
	if len(files) < 3 {
		t.Fatalf("names only %v", files)
	}
	for _, file := range files {
		w := get("GET", file[1])
		kept := strings.Contains(w.Header().Get("Cache-Control"), "immutable")
		if w.Code != http.StatusOK || kept != strings.HasPrefix(file[1], "/assets/") {
			t.Errorf("%s: %d, %q", file[1], w.Code, w.Header().Get("Cache-Control"))
		}
	}
	for path, want := range map[string]int{"/api/overview": 404, "/dashboard.go": 404, "/assets/gone.js": 404} {
		if w := get("GET", path); w.Code != want || strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	if w := get("POST", "/"); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d", w.Code)
	}
}
