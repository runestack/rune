package instance

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// usersAtBindStore records, at the binder's volume write, which instances
// types.VolumeUsers then reports for the volume.
type usersAtBindStore struct {
	*store.TestStore
	users []string
}

func (s *usersAtBindStore) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeVolume && s.users == nil {
		var vol types.Volume
		var all []types.Instance
		if err := s.TestStore.Get(ctx, rt, ns, name, &vol); err == nil && s.TestStore.ListAll(ctx, types.ResourceTypeInstance, &all) == nil {
			s.users = []string{}
			for _, u := range types.VolumeUsers(vol, all, "") {
				s.users = append(s.users, u.Name)
			}
		}
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// A reader sharing a volume leaves the claim with its holder, so it is a
// user only through its recorded mounts. They are stored before it binds,
// so a delete or detach after that point sees it.
func TestResolveMounts_RecordsIntendedMountsBeforeBinding(t *testing.T) {
	holder := mounting(types.Instance{ID: "id-w", Name: "api-w", NodeID: "node-b", Status: types.InstanceStatusRunning}, false)
	ts, _ := claimFixture(t, types.AccessModeRWX, "node-b", "default/api-w", holder)
	reader := &types.Instance{ID: "id-r", Name: "web-0", Namespace: "default", NodeID: "node-b", Status: types.InstanceStatusPending}
	require.NoError(t, ts.Create(context.Background(), types.ResourceTypeInstance, "default", reader.ID, reader))

	rec := &usersAtBindStore{TestStore: ts}
	ic := NewController(rec, manager.NewTestRunnerManager(nil), log.NewLogger())
	ic.SetEndpointPublisher(nil, "node-b")
	svc := &types.Service{Name: "web", Namespace: "default", Volumes: []types.VolumeMount{
		{Name: "data", MountPath: "/data", ReadOnly: true, Claim: &types.VolumeClaim{Name: "data"}},
	}}
	require.NoError(t, ic.resolveMounts(context.Background(), svc, reader))

	assert.ElementsMatch(t, []string{"api-w", "web-0"}, rec.users, "the reader must be a user by the time it binds")
}

// All of an instance's volumes are recorded in one write, and a mount
// recorded before keeps its resolved source.
func TestRecordIntendedMounts(t *testing.T) {
	ts := store.NewTestStore()
	ctx := context.Background()
	in := &types.Instance{ID: "id-0", Name: "db-0", Namespace: "default", Ordinal: 0, Metadata: &types.InstanceMetadata{
		VolumeMounts: []types.ResolvedVolumeMount{{Name: "data", MountPath: "/data", VolumeName: "data-db-0", VolumeNamespace: "default", Source: "/mnt/data"}},
	}}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", in.ID, in))
	svc := &types.Service{Name: "db", Namespace: "default", Volumes: []types.VolumeMount{
		{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{}},
		{Name: "logs", MountPath: "/logs", Claim: &types.VolumeClaim{Name: "ops/logs"}},
	}}
	b := &mountBinder{store: ts}
	require.NoError(t, b.recordIntendedMounts(ctx, svc, in))

	var stored types.Instance
	require.NoError(t, ts.Get(ctx, types.ResourceTypeInstance, "default", in.ID, &stored))
	require.Len(t, stored.Metadata.VolumeMounts, 2)
	assert.Equal(t, types.ResolvedVolumeMount{Name: "data", MountPath: "/data", VolumeName: "data-db-0", VolumeNamespace: "default", Source: "/mnt/data"},
		stored.Metadata.VolumeMounts[0])
	assert.Equal(t, types.ResolvedVolumeMount{Name: "logs", MountPath: "/logs", VolumeName: "logs", VolumeNamespace: "ops"},
		stored.Metadata.VolumeMounts[1])
}

// A ReadWriteOnce writer that has recorded its mounts but not yet taken the
// claim does not refuse another writer: the claim's compare-and-set decides
// between them. Otherwise two such writers would refuse each other forever.
func TestBind_WriterStillBindingDoesNotBlock(t *testing.T) {
	pending := mounting(types.Instance{ID: "id-p", Name: "api-p", NodeID: "node-b", Status: types.InstanceStatusPending}, false)
	ts, ic := claimFixture(t, types.AccessModeRWO, "node-b", "default/api-old", pending)
	require.NoError(t, bindData(ic, &types.Instance{ID: "id-new", Name: "api-new"}))
	assert.Equal(t, "default/api-new", storedData(t, ts).BoundClaim)
}
