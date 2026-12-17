package instance

import (
	"context"
	"fmt"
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

// A step that fails can leave half its output, so it must run again. One that
// finished must not: many refuse to run on their own output.
func TestFreshVolume_FinishesWhatItStarted(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	never := types.InitStepRestartNever
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: never},
		types.InitStep{Name: "check", Image: "x", Command: "x", RestartPolicy: never, RunIf: types.RunIf{Type: types.RunIfAlways}})
	fails := "seed"
	var ran []string
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		ran = append(ran, step.Name)
		f.write(step.Name)
		if step.Name == fails {
			return 1, nil
		}
		return 0, nil
	}
	start := func(want ...string) error {
		ran = nil
		err := c.runInitSteps(ctx, tr, f.svc, f.inst)
		assert.Equal(t, want, ran)
		return err
	}
	require.Error(t, start("format", "seed"))
	assert.Equal(t, types.InstanceStatusFailed, f.inst.Status)
	assert.Empty(t, f.volume().InitializedFor)
	fails = "check"
	require.Error(t, start("seed", "check"))
	fails = ""
	require.NoError(t, start("check"))
	assert.Contains(t, f.volume().InitializedFor, initStepServiceKey(f.svc))
	assert.Empty(t, f.volume().Initializing)
	require.NoError(t, start("check"))
}

// A volume where a step may try again says nothing about the others.
func TestFreshVolume_EachVolumeCountsForItself(t *testing.T) {
	format := types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever}
	warm := types.InitStep{Name: "warm", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever, Volumes: []string{"cache"}}
	setup := func(t *testing.T, cache types.ResolvedVolumeMount) (*freshVolume, func() []string) {
		ctx, ts, tr, c := setupTestController(t)
		f := newFreshVolume(t, ts, warm, format)
		require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", "cache", &types.Volume{ID: "cache", Name: "cache", Namespace: "default"}))
		f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts, cache)
		return f, func() (ran []string) {
			tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
				ran = append(ran, step.Name)
				return 1, nil
			}
			require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			return ran
		}
	}
	t.Run("another volume", func(t *testing.T) {
		f, start := setup(t, types.ResolvedVolumeMount{Name: "cache", VolumeName: "cache", Source: t.TempDir()})
		f.write("rows")
		require.Equal(t, []string{"warm"}, start())
		f.svc.InitSteps = []types.InitStep{format, warm}
		require.Equal(t, []string{"warm"}, start(), "format must not run: data holds rows")
	})
	t.Run("another directory of it", func(t *testing.T) {
		f, start := setup(t, types.ResolvedVolumeMount{Name: "cache", VolumeName: "data", SubPath: "cache"})
		f.write("pg/rows")
		require.NoError(t, os.Mkdir(filepath.Join(f.dir, "cache"), 0o755))
		f.inst.Metadata.VolumeMounts[0].SubPath, f.inst.Metadata.VolumeMounts[1].Source = "pg", f.dir
		require.Equal(t, []string{"warm"}, start())
		f.svc.InitSteps = []types.InitStep{format, warm}
		require.Equal(t, []string{"warm"}, start())
	})
	t.Run("a read-only one", func(t *testing.T) {
		conf := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(conf, "db.conf"), nil, 0o644))
		f, start := setup(t, types.ResolvedVolumeMount{Name: "conf", VolumeName: "cache", Source: conf, ReadOnly: true})
		f.svc.InitSteps = []types.InitStep{format}
		require.Equal(t, []string{"format"}, start(), "a step can't erase it")
	})
	t.Run("a file", func(t *testing.T) {
		f, start := setup(t, types.ResolvedVolumeMount{Name: "cache", VolumeName: "cache", Source: t.TempDir()})
		f.write("app.db")
		f.inst.Metadata.VolumeMounts[0].SubPath = "app.db"
		require.Equal(t, []string{"warm"}, start())
	})
}

// Once a main container that can write there starts, what the volume holds may
// be its data, and a step must not try again.
func TestFreshVolume_NoRetryOnceAServiceRan(t *testing.T) {
	type start func(*freshVolume, *types.Service, *types.Instance) error
	for name, tc := range map[string]struct {
		main  func(t *testing.T, f *freshVolume, start start)
		retry int
	}{
		"the same service without its steps": {main: func(t *testing.T, f *freshVolume, start start) {
			svc := *f.svc
			svc.InitSteps = nil
			require.NoError(t, start(f, &svc, f.inst))
		}},
		"another service": {main: func(t *testing.T, f *freshVolume, start start) {
			require.NoError(t, start(f, &types.Service{ID: "other", Namespace: "default"}, f.inst))
		}},
		"another service, in another directory": {retry: 1, main: func(t *testing.T, f *freshVolume, start start) {
			other := *f.inst
			mount := f.inst.Metadata.VolumeMounts[0]
			mount.SubPath = "pgother"
			other.Metadata = &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{mount}}
			require.NoError(t, start(f, &types.Service{ID: "other", Namespace: "default"}, &other))
		}},
		"another service, which only reads": {retry: 1, main: func(t *testing.T, f *freshVolume, start start) {
			other := *f.inst
			mount := f.inst.Metadata.VolumeMounts[0]
			mount.ReadOnly = true
			other.Metadata = &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{mount}}
			require.NoError(t, start(f, &types.Service{ID: "other", Namespace: "default"}, &other))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
			require.NoError(t, os.Mkdir(filepath.Join(f.dir, "pg"), 0o755))
			f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
			tr.InitExitCode = 1
			require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			tc.main(t, f, func(_ *freshVolume, svc *types.Service, inst *types.Instance) error {
				return c.runInitSteps(ctx, tr, svc, inst)
			})
			f.write("pg/rows")
			tr.InitCalls, tr.InitExitCode = nil, 0
			require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			assert.Len(t, tr.InitCalls, tc.retry)
		})
	}
}

// The spec can name a directory that isn't there, next to one full of data.
func TestFreshVolume_AMissingDirectoryIsNotRecorded(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	f.inst.Metadata.VolumeMounts[0].SubPath = "typo"
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Empty(t, f.volume().Initializing)

	f.inst.Metadata.VolumeMounts[0].Source = ""
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "no path on this node")
}

// On a volume that several can write to, the data there can be another
// service's at any time, also between two tries of a step.
func TestFreshVolume_NotNextToARunningWriter(t *testing.T) {
	for name, tc := range map[string]struct {
		mode     types.AccessMode
		status   types.InstanceStatus
		readOnly bool
		subPath  string
		from     int // the call of a step during which it starts, 0 for before
		runs     []string
	}{
		"RWX, before":                {mode: types.AccessModeRWX},
		"ROX, before":                {mode: types.AccessModeROX},
		"during the first try":       {mode: types.AccessModeROX, from: 1, runs: []string{"format"}},
		"during the first step":      {mode: types.AccessModeROX, from: 2, runs: []string{"format", "format"}},
		"it only reads":              {mode: types.AccessModeROX, readOnly: true, runs: []string{"format", "format", "seed"}},
		"it uses another directory":  {mode: types.AccessModeROX, subPath: "other", runs: []string{"format", "format", "seed"}},
		"it hasn't started its main": {mode: types.AccessModeROX, status: types.InstanceStatusInitializing, runs: []string{"format", "format", "seed"}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			f := newFreshVolume(t, ts,
				types.InitStep{Name: "format", Image: "x", Command: "x"},
				types.InitStep{Name: "seed", Image: "x", Command: "x"})
			require.NoError(t, os.Mkdir(filepath.Join(f.dir, "pg"), 0o755))
			f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
			v := f.volume()
			v.AccessMode, v.BoundNode = tc.mode, "n"
			require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
			web := &types.Instance{ID: "web-0", Name: "web-0", Namespace: "default", NodeID: "n", Status: types.InstanceStatusRunning}
			if tc.status != "" {
				web.Status = tc.status
			}
			mount := f.inst.Metadata.VolumeMounts[0]
			mount.ReadOnly = tc.readOnly
			if tc.subPath != "" {
				mount.SubPath = tc.subPath
			}
			web.Metadata = &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{mount}}
			if tc.from == 0 {
				require.NoError(t, ts.CreateInstance(ctx, web))
			}
			var ran []string
			tr.InitFunc = func(n int, step types.InitStep) (int, error) {
				ran = append(ran, step.Name)
				f.write("pg/" + step.Name)
				if n == tc.from {
					require.NoError(t, ts.CreateInstance(ctx, web))
				}
				if n == 1 {
					return 1, nil // so format is tried twice
				}
				return 0, nil
			}
			err := c.runInitSteps(ctx, tr, f.svc, f.inst)
			assert.Equal(t, tc.from == 1, err != nil, "%v", err)
			assert.Equal(t, tc.runs, ran)
		})
	}
}

// A step that makes another's directory can fail before it does.
func TestFreshVolume_ADirectoryNotMadeYet(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "mkdir", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	v := f.volume()
	v.AccessMode, v.BoundNode = types.AccessModeROX, "n"
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
	pg := f.inst.Metadata.VolumeMounts[0]
	pg.Name, pg.SubPath = "pg", "pg"
	f.inst.Metadata.VolumeMounts = []types.ResolvedVolumeMount{pg, f.inst.Metadata.VolumeMounts[0]}
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	tr.InitExitCode = 0
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Len(t, tr.InitCalls, 2)
}

// A step can make the directory that the next one works in.
func TestFreshVolume_ADirectoryMadeByAStep(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "mkdir", Image: "x", Command: "x", Volumes: []string{"data"}},
		types.InitStep{Name: "format", Image: "x", Command: "x", Volumes: []string{"pg"}, RestartPolicy: types.InitStepRestartNever})
	pg := f.inst.Metadata.VolumeMounts[0]
	pg.Name, pg.SubPath = "pg", "pg"
	f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts, pg)
	var ran []string
	tr.InitFunc = func(n int, step types.InitStep) (int, error) {
		ran = append(ran, step.Name)
		f.write("pg/" + step.Name)
		return n - 1, nil // only the first call succeeds
	}
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		ran = append(ran, step.Name)
		return 0, nil
	}
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, []string{"mkdir", "format", "format"}, ran)
}

// Replicas can share a read-only volume. The first one's step says nothing
// about the others' own volumes.
func TestFreshVolume_EachReplicaIsInitialized(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	for i := range 2 {
		name := fmt.Sprintf("data-%d", i)
		require.NoError(t, ts.Create(ctx, types.ResourceTypeVolume, "default", name, &types.Volume{ID: name, Name: name, Namespace: "default"}))
		inst := &types.Instance{ID: fmt.Sprint("r", i), Name: fmt.Sprint("r", i), Namespace: "default", Metadata: &types.InstanceMetadata{
			VolumeMounts: []types.ResolvedVolumeMount{
				{Name: "conf", VolumeName: "data", Source: f.dir, ReadOnly: true},
				{Name: "data", VolumeName: name, Source: t.TempDir()},
			}}}
		require.NoError(t, ts.CreateInstance(ctx, inst))
		require.NoError(t, c.runInitSteps(ctx, tr, f.svc, inst))
		assert.Len(t, tr.InitCalls, i+1)
	}
}

// The warning says to empty the volume, so that must work.
func TestFreshVolume_RunsOnceTheVolumeIsEmptied(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "check", Image: "x", Command: "x", RunIf: types.RunIf{Type: types.RunIfAlways}})
	f.write("rows")
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Len(t, tr.InitCalls, 1)
	require.NoError(t, os.Remove(filepath.Join(f.dir, "rows")))
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, "format", tr.InitCalls[1].Step.Name)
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
	v.Initializing = map[string]types.VolumeInit{initStepServiceKey(f.svc): {SubPaths: []string{"."}}}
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
