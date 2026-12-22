package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The dashboard header stops an ordinary cross-site POST but not a DNS rebind:
// a name the attacker controls, re-pointed at 127.0.0.1, is same-origin as far
// as the browser is concerned and may set any header it likes. The name the
// request was addressed to is what still tells the two apart.
func TestActionsAreRefusedOnANameThatOnlyResolvesHere(t *testing.T) {
	srv := New(Options{Addr: "127.0.0.1:7777", Host: "atlas", AllowedHosts: []string{"crq.example.test"}})

	for _, host := range []string{
		"127.0.0.1:7777", "[::1]:7777", "192.168.1.4:7777", // an IP literal cannot be rebound
		"localhost:7777", "crq.localhost:7777",
		"atlas", "atlas.local:7777", "atlas.tail1234.ts.net", // the same machine, however it is reached
		"crq.example.test:7777", // named with --allow-host
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/action/hold", nil)
		req.Host = host
		if err := srv.AddressedHere(req); err != nil {
			t.Errorf("Host %q was refused: %v", host, err)
		}
	}
	for _, host := range []string{
		"", "evil.test:7777", "crq.example.test.evil.test:7777",
		// The machine is called `atlas`, and this name is not it: a zone its
		// owner controls, pointed here, is the rebinding the check is for.
		"atlas.attacker.example:7777", "atlas.evil.test",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/action/hold", nil)
		req.Host = host
		if err := srv.AddressedHere(req); err == nil {
			t.Errorf("Host %q was accepted; a page on that name could act on this fleet", host)
		}
	}

	// And an Origin that contradicts the Host is not a same-origin request
	// whatever it claims, even when the Host itself is one we answer to.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/action/hold", nil)
	req.Host = "localhost:7777"
	req.Header.Set("Origin", "http://evil.test")
	if err := srv.AddressedHere(req); err == nil {
		t.Error("a cross-origin POST to localhost was accepted")
	}
}
