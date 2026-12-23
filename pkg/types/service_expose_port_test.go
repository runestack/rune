package types

import (
	"strings"
	"testing"
)

// Service.Validate refuses an exposed service whose expose.port names no
// declared port: such a service produces no ingress route, so (for a clientCert
// service) its host is never marked as requiring a certificate, which could
// leave a plain sibling route open. A port referenced by name or by number is
// accepted.
func TestService_Validate_ExposePortMustBeDeclared(t *testing.T) {
	base := func() *Service {
		return &Service{
			ID: "svc-1", Name: "svc", Namespace: "default",
			Image: "nginx:latest", Scale: 1, Status: ServiceStatusPending,
			Ports: []ServicePort{{Name: "http", Port: 8080}},
		}
	}

	// A declared port referenced by name, and by number, both validate.
	for _, ref := range []string{"http", "8080"} {
		s := base()
		s.Expose = &ServiceExpose{Port: ref, Host: "app.example.com"}
		if err := s.Validate(); err != nil {
			t.Fatalf("expose.port=%q (declared) rejected: %v", ref, err)
		}
	}

	// An undeclared port, by name or by number, is refused with the port message.
	for _, ref := range []string{"nope", "9999"} {
		s := base()
		s.Expose = &ServiceExpose{Port: ref, Host: "app.example.com"}
		err := s.Validate()
		if err == nil {
			t.Fatalf("expose.port=%q (undeclared) accepted; want refusal", ref)
		}
		if !strings.Contains(err.Error(), "must reference a declared service port") {
			t.Fatalf("expose.port=%q: wrong error: %v", ref, err)
		}
	}

	// An empty expose.port is still caught by the existing required-check first.
	s := base()
	s.Expose = &ServiceExpose{Host: "app.example.com"}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "expose port is required") {
		t.Fatalf("empty expose.port: got %v, want 'expose port is required'", err)
	}
}
