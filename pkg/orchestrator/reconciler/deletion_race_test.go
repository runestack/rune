package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// afterGetStore runs then once, right after a service is read.
type afterGetStore struct {
	*store.TestStore
	then func()
}

func (s *afterGetStore) Get(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}) error {
	err := s.TestStore.Get(ctx, rt, ns, name, target)
	if then := s.then; then != nil && rt == types.ResourceTypeService {
		s.then = nil
		then()
	}
	return err
}

// A release rollback lifts the teardown its own prune started. If that lands
// after the reconciler read the service as ready to remove, the restored
// service must not be removed. Nor may one deleted again since, which has
// cleanup to run first.
func TestReconcileDeletion_KeepsAServiceWhoseTeardownChanged(t *testing.T) {
	again := time.Now()
	for _, tc := range []struct {
		name string
		meta types.ServiceMetadata
	}{
		{"lifted", types.ServiceMetadata{}},
		{"lifted, then deleted again", types.ServiceMetadata{DeletionTimestamp: &again,
			Finalizers: []types.FinalizerType{types.FinalizerTypeInstanceCleanup}}},
	} {
		t.Run(tc.name, func(t *testing.T) { testTeardownChanged(t, tc.meta) })
	}
}

func testTeardownChanged(t *testing.T, now types.ServiceMetadata) {
	ctx := context.Background()
	st := &afterGetStore{TestStore: store.NewTestStore()}
	r := New(st, instancectl.NewFakeController(), health.NewFakeController(), log.NewTestLogger())

	deleted := time.Now()
	svc := &types.Service{ID: "web", Name: "web", Namespace: "default", Status: types.ServiceStatusDeleted,
		Metadata: &types.ServiceMetadata{DeletionTimestamp: &deleted}}
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", svc))

	st.then = func() {
		var cur types.Service
		require.NoError(t, st.UpdateFunc(ctx, types.ResourceTypeService, "default", "web", &cur, func() error {
			md := now
			cur.Metadata = &md
			return nil
		}))
	}
	require.NoError(t, r.reconcileService(ctx, svc))

	var got types.Service
	require.NoError(t, st.Get(ctx, types.ResourceTypeService, "default", "web", &got), "the service was removed")
	assert.Equal(t, now.Finalizers, got.Metadata.Finalizers)
	assert.Equal(t, 1, r.queue.Len(), "nothing would look at the service again")
}
