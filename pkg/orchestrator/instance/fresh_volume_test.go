package instance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type freshVolume struct {
	t    *testing.T
	ts   *store.TestStore
	dir  string
	svc  *types.Service
	inst *types.Instance
}

func newFreshVolume(t *testing.T, ts *store.TestStore, steps ...types.InitStep) *freshVolume {
	shrinkInitBackoffs(t)
	ctx := context.Background()
	f := &freshVolume{t: t, ts: ts, dir: t.TempDir()}
	f.svc = makeInitStepService(ctx, t, ts, "db", steps)
	require.NoError(t, ts.CreateService(ctx, f.svc))
	require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "data", Name: "data", Namespace: "default", Status: types.VolumeStatusBound}))
	f.inst = &types.Instance{ID: "db-0", Name: "db-0", ServiceID: f.svc.ID, Namespace: "default",
		Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{
			{Name: "data", VolumeName: "data", VolumeNamespace: "default", MountPath: "/data", Source: f.dir},
		}}}
	require.NoError(t, ts.CreateInstance(ctx, f.inst))
	return f
}

func (f *freshVolume) write(path string) {
	require.NoError(f.t, os.MkdirAll(filepath.Dir(filepath.Join(f.dir, path)), 0o755))
	require.NoError(f.t, os.WriteFile(filepath.Join(f.dir, path), []byte("x"), 0o644))
}

func (f *freshVolume) volume() *types.Volume {
	var v types.Volume
	require.NoError(f.t, f.ts.Get(context.Background(), types.ResourceTypeVolume, "default", "data", &v))
	return &v
}

// The service has no record on any of these volumes.
func TestFreshVolume_LooksAtWhatTheVolumeHolds(t *testing.T) {
	for name, tc := range map[string]struct {
		holds, subPath string
		runs           int
	}{
		"nothing":                       {runs: 1},
		"data":                          {holds: "rows"},
		"a new filesystem":              {holds: "lost+found/x", runs: 1},
		"data in the mounted directory": {holds: "pg/rows", subPath: "pg"},
		"another service's, in its own": {holds: "other/rows", subPath: "pg", runs: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
			f.inst.Metadata.VolumeMounts[0].SubPath = tc.subPath
			if tc.holds != "" {
				f.write(tc.holds)
			}
			require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			assert.Len(t, tr.InitCalls, tc.runs)
			if tc.runs == 0 {
				assert.Contains(t, f.inst.InitStates[0].Message, "default/data already holds data")
			}
		})
	}
}

// A step that fails can leave half its output. It must run again, also as a
// new instance, and so must the steps before it.
func TestFreshVolume_FinishesWhatItStarted(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	var ran []string
	seed := errors.New("no network")
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		ran = append(ran, step.Name)
		f.write(step.Name)
		if step.Name == "seed" {
			return 0, seed
		}
		return 0, nil
	}
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, types.InstanceStatusFailed, f.inst.Status)
	assert.Empty(t, f.volume().InitializedFor)

	seed = nil
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, []string{"format", "seed", "format", "seed"}, ran)
	assert.Contains(t, f.volume().InitializedFor, initStepServiceKey(f.svc))
	assert.Empty(t, f.volume().InitStartedFor)

	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Len(t, ran, 4, "it is initialized")
}

// Without the record, the next start would run the step on the service's data.
func TestFreshVolume_TheServiceWaitsForTheRecord(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	tr.InitFunc = func(int, types.InitStep) (int, error) {
		return 0, ts.Delete(context.Background(), types.ResourceTypeVolume, "default", "data")
	}
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "record initialization")
	assert.Equal(t, types.InstanceStatusFailed, f.inst.Status)

	tr.InitCalls = nil
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "read volume")
	assert.Empty(t, tr.InitCalls)
}

// Adding a step later doesn't make an initialized volume fresh.
func TestFreshVolume_AnInitializedVolumeStaysSo(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	v := f.volume()
	v.InitializedFor = map[string]time.Time{initStepServiceKey(f.svc): time.Now()}
	v.InitStartedFor = v.InitializedFor
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Empty(t, tr.InitCalls)
}

// Databases often take their directory for themselves. If runed isn't root, it
// can't look inside.
func TestFreshVolume_ALockedVolumeIsInUse(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read it")
	}
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	require.NoError(t, os.Chmod(f.dir, 0))
	t.Cleanup(func() { _ = os.Chmod(f.dir, 0o700) })
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Empty(t, tr.InitCalls)
}
