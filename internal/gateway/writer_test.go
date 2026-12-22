package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWriterRoute(t *testing.T) {
	var got string
	writer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "too large", http.StatusRequestEntityTooLarge)
			return
		}
		got = r.Method + " " + r.URL.RequestURI() + " " + string(body)
	})
	ask := func(opts Options, body string, header map[string]string) *httptest.ResponseRecorder {
		got = ""
		r := httptest.NewRequest("PUT", "http://127.0.0.1/api/gateway/writer/repos?x=1", strings.NewReader(body))
		r.Header.Set("X-CRQ-Client", "1")
		for k, v := range header {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		New(opts).Handler().ServeHTTP(w, r)
		return w
	}
	token := map[string]string{"Authorization": "Bearer secret"}
	open := Options{Addr: "127.0.0.1:1", Token: "secret", Writer: writer}
	if w := ask(open, "{}", token); w.Code != http.StatusOK || got != "PUT /api/repos?x=1 {}" || w.Header().Get("X-CRQ-Writer") != "1" {
		t.Fatalf("%d, writer got %q", w.Code, got)
	}
	readOnly, noToken, noWriter := open, open, open
	readOnly.ReadOnly, noToken.Token, noWriter.Writer = true, "", nil
	for name, w := range map[string]*httptest.ResponseRecorder{
		"no token given":           ask(open, "{}", nil),
		"a wrong token":            ask(open, "{}", map[string]string{"Authorization": "Bearer other"}),
		"a web page":               ask(open, "{}", map[string]string{"Authorization": "Bearer secret", "Origin": "http://127.0.0.1"}),
		"not a crq client":         ask(open, "{}", map[string]string{"Authorization": "Bearer secret", "X-CRQ-Client": ""}),
		"a read-only server":       ask(readOnly, "{}", token),
		"a server without a token": ask(noToken, "{}", token),
		"a server without writer":  ask(noWriter, "{}", token),
	} {
		if w.Code < 400 || w.Header().Get("X-CRQ-Writer") != "" {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if w := ask(open, strings.Repeat("x", maxAgentIntent+1), token); w.Code != http.StatusRequestEntityTooLarge || got != "" {
		t.Errorf("an endless body: %d", w.Code)
	}
}
