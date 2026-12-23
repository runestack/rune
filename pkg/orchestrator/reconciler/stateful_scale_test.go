package reconciler

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// Scaling a stateful service down removes the highest slots and leaves the
// other replicas running, however old they are.
func TestReconcile_StatefulScaleDownKeepsTheLowestSlots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scale   int
		running []string // oldest first; the ID says which is which
		names   []string
		want    []string // IDs left once it settles
		created []string
		blocked bool // nothing can be created
	}{
		{"created in order", 2, []string{"0", "1", "2"}, []string{"api-0", "api-1", "api-2"}, []string{"0", "1"}, nil, false},
		{"first slot is the newest", 2, []string{"1", "2", "0"}, []string{"api-1", "api-2", "api-0"}, []string{"0", "1"}, nil, false},
		{"to zero", 0, []string{"0", "1"}, []string{"api-0", "api-1"}, nil, nil, false},
		{"a kept slot is empty", 2, []string{"0", "2", "3"}, []string{"api-0", "api-2", "api-3"}, []string{"0", "new-api-1"}, []string{"api-1"}, false},
		{"two hold one slot", 2, []string{"old", "0", "1"}, []string{"api-0", "api-0", "api-1"}, []string{"0", "1"}, nil, false},
		{"left from before it was stateful", 1, []string{"0", "hash"}, []string{"api-0", "api-x7k2p"}, []string{"0"}, nil, false},
		{"the lowest slot can't be filled", 2, []string{"3", "0", "2"}, []string{"api-3", "api-0", "api-2"}, []string{"0", "2"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := setupStore(t)
			svc := &types.Service{ID: "api", Name: "api", Namespace: "default", Image: "db:v1", Scale: tc.scale,
				Metadata: &types.ServiceMetadata{}, Volumes: []types.VolumeMount{{Name: "data", MountPath: "/data",
					ClaimTemplate: &types.VolumeClaimTemplate{Size: "1Gi", AccessMode: types.AccessModeRWO}}}}
			require.NoError(t, st.CreateService(ctx, svc))
			ic := instancectl.NewFakeController()
			base := time.Now().Add(-time.Hour)
			put := func(id, name string, at time.Time) *types.Instance {
				inst := &types.Instance{ID: id, Name: name, Namespace: "default", ServiceName: "api", ServiceID: "api",
					Status: types.InstanceStatusRunning, CreatedAt: at}
				require.NoError(t, st.CreateInstance(ctx, inst))
				return inst
			}
			for i, id := range tc.running {
				ic.AddInstance(put(id, tc.names[i], base.Add(time.Duration(i)*time.Minute)))
			}
			var created []string
			running := len(tc.running)
			ic.CreateInstanceFunc = func(_ context.Context, _ *types.Service, name string, _ int) (*types.Instance, error) {
				if tc.blocked {
					return nil, errors.New("no room")
				}
				created = append(created, name)
				running++
				return put("new-"+name, name, time.Now()), nil
			}
			ic.DeleteInstanceFunc = func(_ context.Context, inst *types.Instance) error {
				running--
				require.GreaterOrEqual(t, running, tc.scale, "dropped below the scale")
				return st.Delete(ctx, types.ResourceTypeInstance, "default", inst.ID)
			}
			r := &Reconciler{store: st, instanceController: ic, healthController: health.NewFakeController(), logger: log.NewTestLogger()}
			for range 4 {
				require.NoError(t, r.reconcileService(ctx, svc))
			}
			var left []types.Instance
			require.NoError(t, st.List(ctx, types.ResourceTypeInstance, "default", &left))
			var ids []string
			for _, inst := range left {
				if inst.ServiceName == "api" {
					ids = append(ids, inst.ID)
				}
			}
			slices.Sort(ids)
			require.Equal(t, tc.want, ids)
			require.Equal(t, tc.created, created)
		})
	}
}
