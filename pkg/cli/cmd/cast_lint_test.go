package cmd

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
)

// An invalid DNS-1123 resource name must be caught by the rendered-cast lint
// (before plan/apply), not deferred to a mid-apply server error.
func TestRenderedRelease_LintCatchesBadName(t *testing.T) {
	r := &renderedRelease{payloads: newCastPayloads()}
	r.payloads.configmaps["configmap/default/Bad_Name!"] = &types.Configmap{
		Name: "Bad_Name!", Namespace: "default", Data: map[string]string{"k": "v"},
	}
	err := r.lint()
	if err == nil {
		t.Fatal("expected lint error for invalid configmap name, got nil")
	}
	if !strings.Contains(err.Error(), "Bad_Name!") || !strings.Contains(err.Error(), "invalid name") {
		t.Errorf("error should name the offending resource: %v", err)
	}
}

// An invalid namespace is also caught.
func TestRenderedRelease_LintCatchesBadNamespace(t *testing.T) {
	r := &renderedRelease{payloads: newCastPayloads()}
	r.payloads.secrets["secret/Bad_NS/creds"] = &types.Secret{
		Name: "creds", Namespace: "Bad_NS", Data: map[string]string{"t": "x"},
	}
	if err := r.lint(); err == nil {
		t.Fatal("expected lint error for invalid namespace, got nil")
	}
}

// Valid names pass cleanly.
func TestRenderedRelease_LintPassesValid(t *testing.T) {
	r := &renderedRelease{payloads: newCastPayloads()}
	r.payloads.configmaps["configmap/default/app-settings"] = &types.Configmap{
		Name: "app-settings", Namespace: "default", Data: map[string]string{"k": "v"},
	}
	r.payloads.secrets["secret/default/creds"] = &types.Secret{
		Name: "creds", Namespace: "default", Data: map[string]string{"t": "x"},
	}
	if err := r.lint(); err != nil {
		t.Fatalf("expected no lint error for valid resources, got %v", err)
	}
}

func TestRenderedRelease_WarnsAboutAHostPathFromASecret(t *testing.T) {
	fromSecret := map[string]string{"hostPath": "secret:paths/data"}
	r := &renderedRelease{payloads: newCastPayloads()}
	r.payloads.volumes["volume/default/b"] = &types.Volume{Name: "b", Parameters: fromSecret}
	r.payloads.volumes["volume/default/c"] = &types.Volume{Name: "c", Parameters: fromSecret}
	r.payloads.volumes["volume/default/a"] = &types.Volume{Name: "a", Parameters: map[string]string{"hostPath": "/srv/a"}}
	r.payloads.services["service/default/db"] = &types.Service{
		Name: "db", Scale: 1, UpdateStrategy: &types.UpdateStrategy{Type: types.UpdateRecreate},
		Volumes: []types.VolumeMount{{Name: "data", ClaimTemplate: &types.VolumeClaimTemplate{Parameters: fromSecret}}},
	}
	for range 20 { // the order of a map is random
		warns := r.updateWarnings(nil)
		if len(warns) != 3 || !strings.HasPrefix(warns[0], "b: hostpath-from-secret") ||
			!strings.HasPrefix(warns[1], "c: ") || !strings.HasPrefix(warns[2], "db/data: ") {
			t.Fatalf("got %q", warns)
		}
	}
}

// The advisory findings must reach a plain `rune cast`, not just `rune lint`:
// the operator who never runs lint is the one the warnings are for (#208).
func TestRenderedRelease_UpdateWarningsSurfaceOnCast(t *testing.T) {
	r := &renderedRelease{payloads: newCastPayloads()}
	r.payloads.services["service/default/db"] = &types.Service{
		Name: "db", Namespace: "default", Image: "postgres:16", Command: "postgres",
		Runtime: types.RuntimeTypeContainer, Scale: 1,
		UpdateStrategy: &types.UpdateStrategy{Type: types.UpdateRolling},
		Volumes: []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{
			StorageClassName: "local-host", Size: "1Gi", AccessMode: types.AccessModeRWO}}},
	}
	r.payloads.services["service/default/api"] = &types.Service{
		Name: "api", Namespace: "default", Image: "api:1", Command: "api",
		Runtime: types.RuntimeTypeContainer, Scale: 3,
		Ports: []types.ServicePort{{Name: "http", Port: 8080}},
	}

	running := func(_, _ string) (*types.Service, error) {
		old := *r.payloads.services["service/default/db"]
		old.Image = "postgres:15"
		return &old, nil
	}
	warns := r.updateWarnings(running)
	joined := strings.Join(warns, "\n")
	if !strings.Contains(joined, "update-recreates-stateful") {
		t.Errorf("stateful service must be warned about on cast: %v", warns)
	}
	if !strings.Contains(joined, "db: ") || !strings.Contains(joined, "api: ") {
		t.Errorf("every finding must name its service: %v", warns)
	}
	// Map iteration is random; the printed order must not be.
	for i := 0; i < 8; i++ {
		if got := strings.Join(r.updateWarnings(running), "\n"); got != joined {
			t.Fatalf("warning order is not stable:\n%s\n---\n%s", joined, got)
		}
	}

	var buf strings.Builder
	printUpdateWarnings(&buf, warns)
	if !strings.Contains(buf.String(), "⚠") {
		t.Errorf("warnings must print with the same glyph rune lint uses: %q", buf.String())
	}

	// A service with nothing to say prints nothing at all — no blank block.
	quiet := &renderedRelease{payloads: newCastPayloads()}
	quiet.payloads.services["service/default/worker"] = &types.Service{
		Name: "worker", Namespace: "default", Image: "w:1", Command: "w",
		Runtime: types.RuntimeTypeContainer, Scale: 3,
	}
	buf.Reset()
	printUpdateWarnings(&buf, quiet.updateWarnings(nil))
	if buf.String() != "" {
		t.Errorf("a clean release must print no warning block, got %q", buf.String())
	}
}

// A cast that replaces no running replica doesn't announce that they all go.
func TestRenderedRelease_RecreateWarningOnlyIfReplicasAreReplaced(t *testing.T) {
	service := func(change func(*types.Service)) *types.Service {
		s := &types.Service{
			Name: "db", Namespace: "prod", Image: "postgres:16", Command: "postgres",
			Runtime: types.RuntimeTypeContainer, Scale: 2,
			Volumes: []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{
				StorageClassName: "local", Size: "1Gi", AccessMode: types.AccessModeRWO}}},
		}
		if change != nil {
			change(s)
		}
		return s
	}
	image := func(s *types.Service) { s.Image = "postgres:17" }
	for name, tc := range map[string]struct {
		old  *types.Service
		err  error
		cast *types.Service
		want bool
	}{
		"new image":             {old: service(nil), cast: service(image), want: true},
		"new mount path":        {old: service(nil), cast: service(func(s *types.Service) { s.Volumes[0].MountPath = "/d" }), want: true},
		"nothing changed":       {old: service(nil), cast: service(nil)},
		"only the claim":        {old: service(nil), cast: service(func(s *types.Service) { s.Volumes[0].ClaimTemplate.ReclaimPolicy = "delete" })},
		"only the scale":        {old: service(nil), cast: service(func(s *types.Service) { s.Scale = 3 })},
		"first cast":            {err: fmt.Errorf("service %w", client.ErrNotFound), cast: service(nil)},
		"was scaled to 0":       {old: service(func(s *types.Service) { s.Scale = 0 }), cast: service(image)},
		"is scaled to 0":        {old: service(nil), cast: service(func(s *types.Service) { image(s); s.Scale = 0 })},
		"server doesn't answer": {err: errors.New("timeout"), cast: service(nil), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := &renderedRelease{payloads: newCastPayloads()}
			r.payloads.services["service/prod/db"] = tc.cast
			warns := r.updateWarnings(func(namespace, name string) (*types.Service, error) {
				if namespace != "prod" || name != "db" {
					t.Errorf("read %s/%s", namespace, name)
				}
				return tc.old, tc.err
			})
			if got := strings.Contains(strings.Join(warns, "\n"), types.WarnRecreatesStateful); got != tc.want {
				t.Errorf("warned = %v, want %v: %v", got, tc.want, warns)
			}
		})
	}
}

// The other warnings are about the file, so they appear even if nothing is
// replaced.
func TestRenderedRelease_OtherWarningsDontDependOnReplacement(t *testing.T) {
	web := &types.Service{
		Name: "web", Namespace: "prod", Image: "web:1", Runtime: types.RuntimeTypeContainer, Scale: 1,
		Ports: []types.ServicePort{{Name: "http", Port: 8080}},
	}
	r := &renderedRelease{payloads: newCastPayloads()}
	r.payloads.services["service/prod/web"] = web
	for name, err := range map[string]error{"unchanged": nil, "first cast": client.ErrNotFound} {
		warns := strings.Join(r.updateWarnings(func(_, _ string) (*types.Service, error) { return web, err }), "\n")
		for _, want := range []string{"update-needs-readiness", "update-runs-two-copies"} {
			if !strings.Contains(warns, want) {
				t.Errorf("%s: %s is missing: %v", name, want, warns)
			}
		}
	}
}
