package types

import "testing"

func TestValidateMountProjections(t *testing.T) {
	bad := []struct {
		name  string
		mount SecretMount
	}{
		{"parent escape in path", SecretMount{Name: "s", Items: []KeyToPath{{Key: "k", Path: "../outside"}}}},
		{"parent escape mid-path", SecretMount{Name: "s", Items: []KeyToPath{{Key: "k", Path: "a/../../outside"}}}},
		{"parent escape in key", SecretMount{Name: "s", Items: []KeyToPath{{Key: "../x", Path: "f"}}}},
		{"empty key", SecretMount{Name: "s", Items: []KeyToPath{{Key: "", Path: "f"}}}},
		{"nul in path", SecretMount{Name: "s", Items: []KeyToPath{{Key: "k", Path: "a\x00b"}}}},
		{"path is the mount dir", SecretMount{Name: "s", Items: []KeyToPath{{Key: "k", Path: "/"}}}},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			if err := ValidateMountProjections([]SecretMount{c.mount}, nil); err == nil {
				t.Fatalf("expected %s to be refused", c.name)
			}
		})
	}

	ok := []SecretMount{
		{Name: "s", Items: []KeyToPath{{Key: "tls.crt", Path: "certs/tls.crt"}}},
		{Name: "s2", Items: []KeyToPath{{Key: "k", Path: ""}}}, // empty path falls back to key
		{Name: "s3"}, // no items at all
		{Name: "s4", Items: []KeyToPath{{Key: "k", Path: "/tls.crt"}}}, // leading slash kept inside, as before
	}
	if err := ValidateMountProjections(ok, nil); err != nil {
		t.Fatalf("valid projections rejected: %v", err)
	}

	// The same rules apply to configmap mounts.
	if err := ValidateMountProjections(nil, []ConfigmapMount{{Name: "c", Items: []KeyToPath{{Key: "k", Path: "../escape"}}}}); err == nil {
		t.Fatal("expected configmap traversal to be refused")
	}
}

// Guards that Service.Validate actually calls ValidateMountProjections — the
// check must be reached through the real entry point, not only in isolation.
// A valid base service passes; a secret or configmap mount whose item path
// leaves the mount dir is refused; a sub-directory and a leading-slash path
// (kept inside the mount) still pass.
func TestServiceValidate_ReachesMountProjectionCheck(t *testing.T) {
	if err := makeBaseService().Validate(); err != nil {
		t.Fatalf("base service should be valid: %v", err)
	}

	bad := []struct {
		name string
		mut  func(s *Service)
	}{
		{"secret item path escapes", func(s *Service) {
			s.SecretMounts = []SecretMount{{Name: "s", MountPath: "/etc/s", SecretName: "sec",
				Items: []KeyToPath{{Key: "k", Path: "../escape"}}}}
		}},
		{"configmap item path escapes", func(s *Service) {
			s.ConfigmapMounts = []ConfigmapMount{{Name: "c", MountPath: "/etc/c", ConfigmapName: "cm",
				Items: []KeyToPath{{Key: "k", Path: "../escape"}}}}
		}},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			s := makeBaseService()
			tc.mut(s)
			if err := s.Validate(); err == nil {
				t.Fatal("Service.Validate should refuse an escaping mount item path")
			}
		})
	}

	ok := []struct {
		name string
		mut  func(s *Service)
	}{
		{"sub-directory path", func(s *Service) {
			s.SecretMounts = []SecretMount{{Name: "s", MountPath: "/etc/s", SecretName: "sec",
				Items: []KeyToPath{{Key: "k", Path: "sub/dir/file"}}}}
		}},
		{"leading slash stays inside", func(s *Service) {
			s.SecretMounts = []SecretMount{{Name: "s", MountPath: "/etc/s", SecretName: "sec",
				Items: []KeyToPath{{Key: "k", Path: "/leading"}}}}
		}},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			s := makeBaseService()
			tc.mut(s)
			if err := s.Validate(); err != nil {
				t.Fatalf("Service.Validate should accept %s: %v", tc.name, err)
			}
		})
	}
}
