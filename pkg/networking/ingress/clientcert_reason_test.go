package ingress

import (
	"net/http"
	"strings"
	"testing"
)

// The refusal log reason is distinct per gate outcome, and the budget-spent 403
// names the per-connection signature-check limit (the actionable cause) rather
// than reporting a bare "not trusted" that an operator cannot act on.
func TestClientCertRefusalReason(t *testing.T) {
	cases := []struct {
		name        string
		code        int
		scheme      string
		nCerts      int
		budgetSpent bool
		wants       []string // all substrings must appear
		notWant     string
	}{
		{"no pool", http.StatusServiceUnavailable, "https", 1, false, []string{"no client-CA pool"}, ""},
		{"wrong sni", http.StatusMisdirectedRequest, "https", 1, false, []string{"SNI"}, ""},
		{"plaintext", http.StatusForbidden, "http", 0, false, []string{"plaintext"}, ""},
		{"no cert", http.StatusForbidden, "https", 0, false, []string{"no client certificate"}, ""},
		{"budget spent", http.StatusForbidden, "https", 1, true, []string{"signature-check limit"}, ""},
		{"not trusted", http.StatusForbidden, "https", 1, false, []string{"not trusted"}, "signature-check limit"},
	}
	for _, tc := range cases {
		got := clientCertRefusalReason(tc.code, tc.scheme, tc.nCerts, tc.budgetSpent)
		for _, w := range tc.wants {
			if !strings.Contains(got, w) {
				t.Errorf("%s: reason %q missing %q", tc.name, got, w)
			}
		}
		if tc.notWant != "" && strings.Contains(got, tc.notWant) {
			t.Errorf("%s: reason %q should not mention %q", tc.name, got, tc.notWant)
		}
	}
}
