package types

import (
	"strings"
	"testing"
)

// An explicit empty list restricts nothing but reads as if it meant "allow no
// one"; it is refused so the intent is written out. A field left out (nil) is
// the deliberate open service and stays valid.
func TestServiceNetworkPolicy_Validate_EmptyList(t *testing.T) {
	cases := []struct {
		name    string
		np      ServiceNetworkPolicy
		wantErr bool
	}{
		{"ingress empty list", ServiceNetworkPolicy{Ingress: []IngressRule{}}, true},
		{"egress empty list", ServiceNetworkPolicy{Egress: []EgressRule{}}, true},
		{"both nil (open)", ServiceNetworkPolicy{}, false},
		{"ingress with a rule", ServiceNetworkPolicy{
			Ingress: []IngressRule{{From: []NetworkPolicyPeer{{Service: "web"}}}},
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.np.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err=%v, wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "empty list") {
				t.Errorf("want an empty-list message, got %q", err)
			}
		})
	}
}

// A single peer may not mix cidr (selects by address) with an identity selector
// (service / namespace / serviceSelector): only the cidr would take effect, so
// the identity selector is silently dropped. Refuse it; cidr or an identity
// selector alone is fine.
func TestServiceNetworkPolicy_Validate_CidrWithIdentity(t *testing.T) {
	peer := func(p NetworkPolicyPeer) ServiceNetworkPolicy {
		return ServiceNetworkPolicy{Ingress: []IngressRule{{From: []NetworkPolicyPeer{p}}}}
	}
	cases := []struct {
		name    string
		np      ServiceNetworkPolicy
		wantErr bool
	}{
		{"cidr + service", peer(NetworkPolicyPeer{CIDR: "10.0.0.0/8", Service: "db"}), true},
		{"cidr + namespace", peer(NetworkPolicyPeer{CIDR: "10.0.0.0/8", Namespace: "team"}), true},
		{"cidr + serviceSelector", peer(NetworkPolicyPeer{CIDR: "10.0.0.0/8", ServiceSelector: map[string]string{"app": "db"}}), true},
		{"cidr alone", peer(NetworkPolicyPeer{CIDR: "10.0.0.0/8"}), false},
		{"service alone", peer(NetworkPolicyPeer{Service: "db"}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.np.Validate()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err=%v, wantErr=%v", err, tc.wantErr)
			}
			if tc.wantErr && !strings.Contains(err.Error(), "cidr") {
				t.Errorf("want a cidr message, got %q", err)
			}
		})
	}
}

// The same two refusals must reach a cast: parsing a castfile resolves each
// service and validates it, so `rune cast` and `rune lint` both reject these
// before anything is sent to the server.
func TestNetworkPolicy_CastfileRefusesEmptyListAndCidrMix(t *testing.T) {
	const head = "services:\n  - name: web\n    namespace: team\n    image: nginx\n    networkPolicy:\n"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"empty ingress list", head + "      ingress: []\n", "empty list"},
		{"empty egress list", head + "      egress: []\n", "empty list"},
		{"cidr with service", head + "      ingress:\n        - from:\n            - cidr: 10.0.0.0/8\n              service: db\n", "cidr"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cf, err := ParseCastFileFromBytes([]byte(tc.body), "team")
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			_, err = cf.GetServices()
			if err == nil {
				t.Fatal("GetServices() should refuse the service")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("want %q in error, got %q", tc.want, err)
			}
		})
	}
}
