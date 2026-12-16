package types

import "testing"

func TestEndpoint_TargetPortFor(t *testing.T) {
	http := ServicePort{Name: "http", Port: 8080, TargetPort: 3000}
	admin := ServicePort{Name: "admin", Port: 8181, TargetPort: 9181}
	for _, tc := range []struct {
		name string
		own  []ServicePort // what the instance was created with
		now  ServicePort   // the service's port today
		want int
	}{
		{"unchanged", []ServicePort{http}, http, 3000},
		{"targetPort changed", []ServicePort{http}, ServicePort{Name: "http", Port: 8080, TargetPort: 4000}, 3000},
		{"targetPort removed", []ServicePort{http}, ServicePort{Name: "http", Port: 8080}, 3000},
		{"targetPort added", []ServicePort{{Name: "http", Port: 8080}}, http, 8080},
		{"renamed", []ServicePort{http}, ServicePort{Name: "web", Port: 8080, TargetPort: 4000}, 3000},
		{"renumbered", []ServicePort{http}, ServicePort{Name: "http", Port: 9090, TargetPort: 4000}, 3000},
		{"two ports swap numbers", []ServicePort{admin, http}, ServicePort{Name: "http", Port: 8181, TargetPort: 4000}, 3000},
		{"second port", []ServicePort{admin, http}, ServicePort{Name: "http", Port: 8080, TargetPort: 4000}, 3000},
		{"port added", []ServicePort{admin}, http, 3000},
		{"no stored ports", nil, http, 3000},
		{"no stored ports or targetPort", nil, ServicePort{Name: "http", Port: 8080}, 8080},
		{"unnamed", []ServicePort{{Port: 8181, TargetPort: 9181}, {Port: 8080, TargetPort: 3000}}, ServicePort{Port: 8080, TargetPort: 4000}, 3000},
		{"UDP port of the same name and number", []ServicePort{{Name: "http", Port: 8080, TargetPort: 5353, Protocol: "UDP"}, http}, http, 3000},
		{"renamed, with a UDP port of the same number", []ServicePort{{Name: "quic", Port: 8080, TargetPort: 5353, Protocol: "UDP"}, http}, ServicePort{Name: "web", Port: 8080, TargetPort: 4000}, 3000},
		{"protocol written in either case", []ServicePort{{Name: "dns", Port: 53, TargetPort: 5353, Protocol: "UDP"}}, ServicePort{Name: "dns", Port: 53, TargetPort: 5454, Protocol: "udp"}, 5353},
	} {
		if got := (Endpoint{Ports: tc.own}).TargetPortFor(tc.now); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}
