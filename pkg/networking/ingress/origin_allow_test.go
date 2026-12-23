package ingress

import (
	"net"
	"testing"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("ParseCIDR(%q): %v", s, err)
	}
	return n
}

func TestRoute_PeerAllowed(t *testing.T) {
	cf := []*net.IPNet{mustCIDR(t, "173.245.48.0/20"), mustCIDR(t, "103.21.244.0/22")}

	// Empty allowlist => allow all (never deny-all).
	open := Route{}
	if !open.PeerAllowed(net.ParseIP("8.8.8.8")) {
		t.Error("empty allowlist must allow all")
	}
	if !open.PeerAllowed(nil) {
		t.Error("empty allowlist must allow even a nil peer")
	}

	r := Route{AllowCIDRs: cf}
	if !r.PeerAllowed(net.ParseIP("173.245.48.5")) {
		t.Error("in-range peer should be allowed")
	}
	if r.PeerAllowed(net.ParseIP("8.8.8.8")) {
		t.Error("out-of-range peer should be denied")
	}
	// Fail closed: unknown peer under an active allowlist is denied.
	if r.PeerAllowed(nil) {
		t.Error("nil peer must be denied when an allowlist is set")
	}

	// DenyAll (a configured allowlist that parsed to nothing) denies every peer,
	// including one that an empty allowlist would otherwise allow.
	deny := Route{DenyAll: true}
	if deny.PeerAllowed(net.ParseIP("8.8.8.8")) {
		t.Error("DenyAll must refuse every peer")
	}
}

func TestPeerIP(t *testing.T) {
	cases := map[string]string{
		"173.245.48.5:54321": "173.245.48.5",
		"173.245.48.5":       "173.245.48.5", // bare IP, no port
		"[2606:4700::1]:443": "2606:4700::1",
		"garbage":            "", // unparseable => nil
	}
	for in, want := range cases {
		got := peerIP(in)
		if want == "" {
			if got != nil {
				t.Errorf("peerIP(%q) = %v, want nil", in, got)
			}
			continue
		}
		if got == nil || !got.Equal(net.ParseIP(want)) {
			t.Errorf("peerIP(%q) = %v, want %s", in, got, want)
		}
	}
}

func TestMTLSGate(t *testing.T) {
	cases := []struct {
		name     string
		required bool // a cert is required for this route/host
		hasPool  bool
		scheme   string
		sniMatch bool
		verified bool
		wantOK   bool
		wantCode int
	}{
		// No certificate required → always proceed, no verification.
		{"not required http", false, false, "http", false, false, true, 0},
		{"not required https", false, false, "https", false, false, true, 0},
		// Required: plaintext is never allowed (no client cert possible).
		{"required http refused", true, true, "http", false, false, false, 403},
		// Required on https but no pool loaded → fail closed.
		{"required https no pool", true, false, "https", false, false, false, 503},
		// Pool present, SNI matches the Host: verified → serve, else 403.
		{"required sni match verified", true, true, "https", true, true, true, 0},
		{"required sni match unverified", true, true, "https", true, false, false, 403},
		// A valid cert is served whatever SNI was used (fixed-SNI proxy): verify
		// runs before the SNI check, so a verified cert on a mismatched SNI is 200.
		{"required sni mismatch verified", true, true, "https", false, true, true, 0},
		// No valid cert AND the SNI did not match the Host → retryable 421.
		{"required sni mismatch unverified", true, true, "https", false, false, false, 421},
	}
	for _, c := range cases {
		called := false
		verify := func() bool { called = true; return c.verified }
		target := verifyTarget{required: c.required, hasPool: c.hasPool}
		code, ok := mtlsGate(c.scheme, target, c.sniMatch, verify)
		if ok != c.wantOK || code != c.wantCode {
			t.Errorf("%s: mtlsGate = (%d, %v), want (%d, %v)", c.name, code, ok, c.wantCode, c.wantOK)
		}
		// Verification runs whenever a cert is required on https with a pool —
		// regardless of SNI (so a valid cert on any SNI is honored).
		wantCalled := c.required && c.scheme == "https" && c.hasPool
		if called != wantCalled {
			t.Errorf("%s: verify called = %v, want %v", c.name, called, wantCalled)
		}
	}
}
