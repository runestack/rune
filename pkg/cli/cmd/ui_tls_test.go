package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A TLS context may hand the dashboard token to https anywhere, or to plaintext
// http only on loopback — never to plaintext on another host.
func TestUIURLAllowedUnderTLS(t *testing.T) {
	cases := []struct {
		base string
		want bool
	}{
		{"https://example.com", true},
		{"https://example.com:8443/ui", true},
		{"http://localhost:9000", true},
		{"http://127.0.0.1:9000", true},
		{"http://[::1]:9000", true},
		{"http://example.com:9000", false},
		{"grpc://example.com:9000", false},
		{"://bad", false},
	}
	for _, c := range cases {
		if got := uiURLAllowedUnderTLS(c.base); got != c.want {
			t.Errorf("uiURLAllowedUnderTLS(%q) = %v, want %v", c.base, got, c.want)
		}
	}
}

// The handoff never follows a redirect: the bearer must not be resent to the
// redirect target. performHandoff fails, and the redirect target sees no
// request (so no Authorization header).
func TestPerformHandoff_RefusesRedirect(t *testing.T) {
	var targetHit bool
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		targetHit = true
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusFound)
	}))
	defer srv.Close()

	_, err := performHandoff(context.Background(), srv.URL, "secret-token")
	if err == nil {
		t.Fatal("expected performHandoff to refuse the redirect")
	}
	if !strings.Contains(err.Error(), "redirect") {
		t.Errorf("error = %q, want it to mention the refused redirect", err)
	}
	if targetHit {
		t.Error("the redirect target was contacted; the token may have been resent")
	}
}
