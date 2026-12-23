package runner

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// The instance controller goes on writing the instance it created, while the
// reconciler reads what List returns, so neither may share it with the runner.
func TestTestRunner_SharesNoInstance(t *testing.T) {
	ctx := context.Background()
	r := NewTestRunner()
	created := &types.Instance{ID: "a", Status: types.InstanceStatusPending}
	require.NoError(t, r.Create(ctx, created))
	created.Status = types.InstanceStatusFailed

	listed, err := r.List(ctx, "")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, types.InstanceStatusPending, listed[0].Status)
	listed[0].Status = types.InstanceStatusFailed

	again, err := r.List(ctx, "")
	require.NoError(t, err)
	require.Equal(t, types.InstanceStatusPending, again[0].Status)
}
