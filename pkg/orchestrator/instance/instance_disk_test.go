package instance

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// fillingStore takes the new instance's record and refuses what follows.
type fillingStore struct{ *store.TestStore }

func (s fillingStore) Update(context.Context, types.ResourceType, string, string, interface{}, ...store.UpdateOption) error {
	return store.ErrDiskSpace
}

// Without its record, the container would be created again at every reconcile.
func TestCreateInstance_NoContainerIfTheDiskFillsUp(t *testing.T) {
	ctx, st, _, _ := setupTestController(t)
	service := instanceControllerCreateTestService(ctx, t, st, "web", types.RestartPolicyAlways)
	tr := runner.NewTestRunner()
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(tr)
	c := NewController(fillingStore{st}, rm, log.NewTestLogger())

	_, err := c.CreateInstance(ctx, service, "web-0", 0)
	require.ErrorIs(t, err, store.ErrDiskSpace)
	require.Empty(t, tr.CreatedInstances)
}
