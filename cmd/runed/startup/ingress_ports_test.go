package startup

import (
	"slices"
	"testing"
)

func TestIngressWildcardPorts(t *testing.T) {
	for _, tc := range []struct {
		http, https string
		dev         bool
		want        []int
	}{
		{"", "", false, []int{80, 443}},
		{"", "", true, []int{8080, 8443}},
		{":8000", "0.0.0.0:8444", false, []int{8000, 8444}},
		{"[::]:80", "", false, []int{80, 443}},
		{"203.0.113.7:80", ":443", false, []int{443}},
		{"203.0.113.7:80", "[2001:db8::1]:443", false, nil},
		{"localhost:80", "", false, []int{443}},
	} {
		if got := ingressWildcardPorts(tc.http, tc.https, tc.dev); !slices.Equal(got, tc.want) {
			t.Errorf("%q, %q, dev=%v: got %v, want %v", tc.http, tc.https, tc.dev, got, tc.want)
		}
	}
}
