package releasectl

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const labelNote = "labels: running instances pick this up when they are next replaced (e.g. rune restart)"

func notesService(mut func(*types.Service)) *types.Service {
	s := &types.Service{
		Name: "web", Namespace: "default", Image: "app:v1", Scale: 2,
		Labels: map[string]string{"team": "a"},
		Expose: &types.ServiceExpose{Port: "http", Host: "web.example.com"},
		Ports:  []types.ServicePort{{Name: "http", Port: 80}, {Name: "admin", Port: 81}},
		Volumes: []types.VolumeMount{{Name: "data", MountPath: "/data",
			ClaimTemplate: &types.VolumeClaimTemplate{StorageClassName: "standard", Size: "10Gi", AccessMode: "ReadWriteOnce"}}},
	}
	if mut != nil {
		mut(s)
	}
	return s
}

func TestNextRollNotes(t *testing.T) {
	cases := []struct {
		name   string
		stored func(*types.Service)
		mut    func(*types.Service)
		want   []string
	}{
		{name: "unchanged"},
		{name: "scale only", mut: func(s *types.Service) { s.Scale = 5 }},
		// Ingress reads expose from the live service, and routes to ports[0].
		{name: "expose is read live", mut: func(s *types.Service) { s.Expose.Port = "admin"; s.Expose.Host = "x.example.com" }},
		{name: "spelling out the default pull policy", mut: func(s *types.Service) { s.ImagePull = types.ImagePullAlways }},
		{name: "label", mut: func(s *types.Service) { s.Labels["team"] = "b" }, want: []string{labelNote}},
		{
			name: "label and pull together",
			mut:  func(s *types.Service) { s.Labels = nil; s.ImagePull = types.ImagePullMissing },
			want: []string{"labels, imagePull: running instances pick this up when they are next replaced (e.g. rune restart)"},
		},
		{
			name: "a template change replaces instances, so the label lands now",
			mut:  func(s *types.Service) { s.Labels["team"] = "b"; s.Image = "app:v2" },
		},
		{name: "nothing running before", stored: func(s *types.Service) { s.Scale = 0 }, mut: func(s *types.Service) { s.Labels["team"] = "b" }},
		{name: "nothing running after", mut: func(s *types.Service) { s.Scale = 0; s.Labels["team"] = "b" }},
		{
			name:   "the process runner pulls no image",
			stored: func(s *types.Service) { s.Runtime = types.RuntimeTypeProcess },
			mut:    func(s *types.Service) { s.Runtime = types.RuntimeTypeProcess; s.ImagePull = types.ImagePullNever },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, nextRollNotes(notesService(tc.stored), notesService(tc.mut)))
		})
	}
}

func claimVolume(name, size string) *types.Volume {
	return &types.Volume{Name: name, Namespace: "default", OwnerService: "default/web",
		StorageClassName: "standard", Size: size, AccessMode: "ReadWriteOnce"}
}

func TestClaimTemplateNotes(t *testing.T) {
	existing := []*types.Volume{claimVolume("data-web-0", "10Gi"), claimVolume("data-web-1", "10Gi")}
	defaultClass := func(s *types.Service) { s.Volumes[0].ClaimTemplate.StorageClassName = "" }
	cases := []struct {
		name   string
		stored func(*types.Service) // nil: no stored service
		mut    func(*types.Service)
		vols   []*types.Volume
		want   []string
	}{
		{name: "matches what exists", vols: existing},
		{
			// A service cast again after deletion: no stored spec to compare.
			name: "an empty class is the default the volume recorded",
			mut:  defaultClass,
			vols: existing,
		},
		{
			name:   "drift from an earlier cast is not repeated",
			stored: func(s *types.Service) { s.Volumes[0].ClaimTemplate.Size = "20Gi" },
			mut:    func(s *types.Service) { s.Volumes[0].ClaimTemplate.Size = "20Gi" },
			vols:   existing,
		},
		{
			name:   "this cast resizes",
			stored: func(*types.Service) {},
			mut:    func(s *types.Service) { s.Volumes[0].ClaimTemplate.Size = "20Gi" },
			vols:   existing,
			want:   []string{"volume data: existing volumes stay 10Gi; only replicas without a volume yet get 20Gi"},
		},
		{name: "no volumes yet", mut: func(s *types.Service) { s.Volumes[0].ClaimTemplate.Size = "20Gi" }},
		{
			name: "resize",
			mut:  func(s *types.Service) { s.Volumes[0].ClaimTemplate.Size = "20Gi" },
			vols: existing,
			want: []string{"volume data: existing volumes stay 10Gi; only replicas without a volume yet get 20Gi"},
		},
		{
			name: "existing volumes of mixed sizes",
			mut:  func(s *types.Service) { s.Volumes[0].ClaimTemplate.Size = "20Gi" },
			vols: []*types.Volume{claimVolume("data-web-0", "10Gi"), claimVolume("data-web-1", "5Gi"), claimVolume("data-web-2", "20Gi")},
			want: []string{"volume data: existing volumes stay 10Gi, 5Gi; only replicas without a volume yet get 20Gi"},
		},
		{
			name: "other template change",
			mut:  func(s *types.Service) { s.Volumes[0].ClaimTemplate.StorageClassName = "fast" },
			vols: existing,
			want: []string{"volume data: the claim template change applies only to replicas without a volume yet"},
		},
		{
			name: "a kept volume never goes from retain to delete",
			mut:  func(s *types.Service) { s.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyDelete },
			vols: []*types.Volume{func() *types.Volume { v := claimVolume("data-web-0", "10Gi"); v.Keep(time.Now()); return v }()},
			want: []string{"volume data: volumes that were kept with reclaimPolicy retain stay that way, though the claimTemplate says delete"},
		},
		{
			name: "also from an earlier cast, that may have failed",
			stored: func(s *types.Service) {
				s.Volumes[0].ClaimTemplate.ReclaimPolicy, s.Volumes[0].ClaimTemplate.Size = types.ReclaimPolicyDelete, "20Gi"
			},
			mut: func(s *types.Service) {
				s.Volumes[0].ClaimTemplate.ReclaimPolicy, s.Volumes[0].ClaimTemplate.Size = types.ReclaimPolicyDelete, "20Gi"
			},
			vols: []*types.Volume{func() *types.Volume { v := claimVolume("data-web-0", "10Gi"); v.Keep(time.Now()); return v }()},
			want: []string{"volume data: volumes that were kept with reclaimPolicy retain stay that way, though the claimTemplate says delete"},
		},
		{
			name: "nor does a leftover",
			mut:  func(s *types.Service) { s.Volumes[0].ClaimTemplate.ReclaimPolicy = types.ReclaimPolicyDelete },
			vols: []*types.Volume{func() *types.Volume {
				v := claimVolume("data-web-0", "10Gi")
				v.Keep(time.Now())
				v.Kept.Leftover = true
				return v
			}()},
			want: []string{"volume data: volumes that were kept with reclaimPolicy retain stay that way, though the claimTemplate says delete"},
		},
		{
			name: "a kept volume takes retain from an old template",
			mut:  func(*types.Service) {},
			vols: []*types.Volume{func() *types.Volume {
				v := claimVolume("data-web-0", "10Gi")
				v.ReclaimPolicy = types.ReclaimPolicyDelete
				v.Keep(time.Now())
				return v
			}(), claimVolume("data-web-1", "10Gi")},
			want: []string{"volume data: volumes that were kept get its reclaimPolicy, retain, unless a release declares them"},
		},
		{
			name: "another service's or another mount's volumes",
			mut:  func(s *types.Service) { s.Volumes[0].ClaimTemplate.Size = "20Gi" },
			vols: []*types.Volume{
				{Name: "data-web-0", Namespace: "default", OwnerService: "default/other", Size: "10Gi"},
				claimVolume("logs-web-0", "10Gi"),
				claimVolume("data-web-x", "10Gi"),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stored *types.Service
			if tc.stored != nil {
				stored = notesService(tc.stored)
			}
			assert.Equal(t, tc.want, claimTemplateNotes(stored, notesService(tc.mut), tc.vols))
		})
	}
}

func TestCast_NotesUpdatesRunningStateWillNotPickUp(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	ref := svcRef("default", "web")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: ref}}}

	cast := func(svc *types.Service) *release.Plan {
		t.Helper()
		_, plan, err := c.Cast(ctx, spec, Payloads{Services: map[string]*types.Service{ref.Key(): svc}})
		require.NoError(t, err)
		require.NotNil(t, plan)
		require.Len(t, plan.Changes, 1)
		return plan
	}

	assert.Empty(t, cast(notesService(nil)).Changes[0].Notes, "a created service has nothing running yet")

	second := cast(notesService(func(s *types.Service) { s.Labels["team"] = "b" }))
	assert.Equal(t, release.ActionUpdate, second.Changes[0].Action)
	assert.Equal(t, []string{labelNote}, second.Changes[0].Notes,
		"notes compare against the service as stored before this cast")

	// Notes come from the volumes that exist, not from the stored spec.
	require.NoError(t, c.volumes.Create(ctx, claimVolume("data-web-0", "10Gi")))
	third := cast(notesService(func(s *types.Service) { s.Labels["team"] = "b"; s.Volumes[0].ClaimTemplate.Size = "20Gi" }))
	assert.Equal(t, []string{"volume data: existing volumes stay 10Gi; only replicas without a volume yet get 20Gi"},
		third.Changes[0].Notes)
}

func TestCast_DetachedCastCarriesNotes(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	ref := svcRef("default", "web")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: ref}}}
	payload := func(svc *types.Service) Payloads {
		return Payloads{Services: map[string]*types.Service{ref.Key(): svc}}
	}
	_, _, err := c.Cast(ctx, spec, payload(notesService(nil)))
	require.NoError(t, err)

	spec.Detach = true
	_, plan, err := c.Cast(ctx, spec, payload(notesService(func(s *types.Service) { s.Labels["team"] = "b" })))
	require.NoError(t, err)
	require.Len(t, plan.Changes, 1)
	assert.Equal(t, []string{labelNote}, plan.Changes[0].Notes)
}

func TestCast_FailedCastCarriesNoNotes(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	ref := svcRef("default", "web")
	// Unmanaged, so the cast conflicts and returns its plan with the error.
	require.NoError(t, c.orch.CreateService(ctx, notesService(nil)))

	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: ref}}}
	_, plan, err := c.Cast(ctx, spec, Payloads{Services: map[string]*types.Service{
		ref.Key(): notesService(func(s *types.Service) { s.Labels["team"] = "b" }),
	}})
	require.Error(t, err)
	require.NotNil(t, plan)
	for _, ch := range plan.Changes {
		assert.Empty(t, ch.Notes)
	}
}

// Such a service may be running on a volume that was never initialized.
func TestCast_NotesInitStepsSkippedDuringIt(t *testing.T) {
	c, _ := newTestController(t)
	ref := svcRef("default", "web")
	svc := notesService(func(s *types.Service) { s.InitSteps = []types.InitStep{{Name: "format"}} })
	instance := func(name, service, reason string, at time.Time) {
		c.orch.(*orchestrator.FakeOrchestrator).AddInstance(&types.Instance{ID: name, Name: name, ServiceName: service, Namespace: "default",
			InitStates: []types.InitStepState{{Name: "format", Status: types.InitStepStatusSkipped, Reason: reason, Message: "because", FinishedAt: at}}})
	}
	later := time.Now().Add(time.Hour)
	instance("web-0", "web", types.InitStepReasonVolumeInUse, later)
	instance("web-1", "web", types.InitStepReasonVolumeInUse, time.Now().Add(-time.Hour))
	instance("web-2", "web", "", later)
	instance("db-0", "db", types.InitStepReasonVolumeInUse, later)
	_, plan, err := c.Cast(context.Background(),
		release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: ref}}},
		Payloads{Services: map[string]*types.Service{ref.Key(): svc}})
	require.NoError(t, err)
	assert.Equal(t, []string{`init step "format" didn't run on web-0: because`}, plan.Changes[0].Notes)
}
