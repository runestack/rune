package instance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/runner"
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
	assert.Contains(t, f.volume().InitializedFor, initializedKey(f.svc, "."))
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
		"another service, with the whole volume": {main: func(t *testing.T, f *freshVolume, start start) {
			other := *f.inst
			mount := f.inst.Metadata.VolumeMounts[0]
			mount.SubPath = ""
			other.Metadata = &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{mount}}
			require.NoError(t, start(f, &types.Service{ID: "other", Namespace: "default"}, &other))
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
			if tc.retry == 0 {
				f.write("pg/rows")
			}
			tr.InitCalls, tr.InitExitCode = nil, 0
			require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			assert.Len(t, tr.InitCalls, tc.retry)
		})
	}
}

// The spec can name a directory that somebody adds later.
func TestFreshVolume_AMissingDirectory(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	f.inst.Metadata.VolumeMounts[0].SubPath = "typo"
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.write("typo/rows")
	tr.InitCalls = nil
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "was changed")
	assert.Empty(t, tr.InitCalls)

	f.inst.Metadata.VolumeMounts[0].Source = ""
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "no path on this node")
}

// On a volume that several can write to, the data there can be another
// service's at any time, also between two tries of a step.
func TestFreshVolume_NotNextToARunningWriter(t *testing.T) {
	for name, tc := range map[string]struct {
		mode     types.AccessMode
		status   types.InstanceStatus
		reason   string
		readOnly bool
		subPath  string
		from     int // the call of a step during which it starts, 0 for before
		runs     []string
	}{
		"RWX, before":                {mode: types.AccessModeRWX},
		"ROX, before":                {mode: types.AccessModeROX},
		"it has the whole volume":    {mode: types.AccessModeRWX, subPath: "."},
		"during the first try":       {mode: types.AccessModeROX, from: 1, runs: []string{"format"}},
		"during the first step":      {mode: types.AccessModeROX, from: 2, runs: []string{"format", "format"}},
		"it only reads":              {mode: types.AccessModeROX, readOnly: true, runs: []string{"format", "format", "seed"}},
		"it uses another directory":  {mode: types.AccessModeROX, subPath: "other", runs: []string{"format", "format", "seed"}},
		"it hasn't started its main": {mode: types.AccessModeROX, status: types.InstanceStatusInitializing, runs: []string{"format", "format", "seed"}},
		"it waits to be created":     {mode: types.AccessModeROX, status: types.InstanceStatusPending, runs: []string{"format", "format", "seed"}},
		"it stopped while runed was down": {mode: types.AccessModeROX, status: types.InstanceStatusPending,
			reason: ReasonStoppedWhileDown},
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
				web.Status, web.StatusReason = tc.status, tc.reason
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
			assert.Contains(t, f.volume().InitializedFor, volumeKey(f.svc), "older versions must leave the other's data alone")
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
	t.Run("freshVolume", func(t *testing.T) {
		directoryMadeByAStep(t, types.RunIfFreshVolume, "mkdir", "format", "format")
	})
	t.Run("always", func(t *testing.T) {
		directoryMadeByAStep(t, types.RunIfAlways, "mkdir", "format", "mkdir", "format")
	})
}

func directoryMadeByAStep(t *testing.T, mkdir types.RunIfType, want ...string) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "mkdir", Image: "x", Command: "x", Volumes: []string{"data"}, RunIf: types.RunIf{Type: mkdir}},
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
	assert.Equal(t, want, ran)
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

// Someone can go back to a version that looks only for the plain key, also
// while a later step keeps the service from starting.
func TestFreshVolume_AnOlderVersionSkipsItToo(t *testing.T) {
	for name, fails := range map[string]bool{"the service started": false, "a later step failed": true} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			f := newFreshVolume(t, ts,
				types.InitStep{Name: "format", Image: "x", Command: "x"},
				types.InitStep{Name: "check", Image: "x", Command: "x", RunIf: types.RunIf{Type: types.RunIfAlways}, RestartPolicy: types.InitStepRestartNever})
			f.write("rows")
			if fails {
				tr.InitFunc = func(int, types.InitStep) (int, error) { return 1, nil }
				require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			} else {
				require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			}
			assert.Contains(t, f.volume().InitializedFor, volumeKey(f.svc))

			// Older versions drop what they don't know when they write a volume.
			v := f.volume()
			v.InitReported, v.Initializing = nil, nil
			require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
			tr.InitFunc, tr.InitCalls = nil, nil
			require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			assert.Equal(t, []string{"check"}, stepNames(tr.InitCalls))
			assert.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[0].Reason, "the key doesn't say it was initialized")
			require.NoError(t, os.Remove(filepath.Join(f.dir, "rows")))
			tr.InitCalls = nil
			require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			assert.Equal(t, []string{"format", "check"}, stepNames(tr.InitCalls))
		})
	}
}

// What an older version recorded still counts once a step was skipped.
func TestFreshVolume_KeepsTheRecordOfAnOlderVersion(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	v := f.volume()
	v.InitializedFor = map[string]time.Time{volumeKey(f.svc): time.Now()}
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
	f.write("old/rows")
	require.NoError(t, os.Mkdir(filepath.Join(f.dir, "new"), 0o755))
	f.inst.Metadata.VolumeMounts[0].SubPath = "new"
	wal := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(wal, "rows"), nil, 0o600))
	f.addVolume("wal", wal)
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[0].Reason)

	f.inst.Metadata.VolumeMounts = f.inst.Metadata.VolumeMounts[:1]
	f.inst.Metadata.VolumeMounts[0].SubPath = "old"
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Empty(t, f.inst.InitStates[0].Reason)
	assert.Empty(t, tr.InitCalls)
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
	v.InitializedFor = map[string]time.Time{volumeKey(f.svc): time.Now()}
	v.Initializing = map[string]types.VolumeInit{initializingKey(f.svc): {Dirs: map[string]types.DirInit{".": {}}}}
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Empty(t, tr.InitCalls)
}

// A rollback deletes the service, so the corrected cast brings another one. It
// goes on where the first stopped.
func TestFreshVolume_TheNextCastFinishesIt(t *testing.T) {
	sub := ""
	setup := func(t *testing.T) (*freshVolume, func(svc *types.Service, want ...string) error) {
		ctx, ts, tr, c := setupTestController(t)
		f := newFreshVolume(t, ts,
			types.InitStep{Name: "format", Image: "x", Command: "x"},
			types.InitStep{Name: "seed", Image: "x", Command: "wrong", RestartPolicy: types.InitStepRestartNever})
		return f, func(svc *types.Service, want ...string) error {
			var ran []string
			tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
				ran = append(ran, step.Name)
				f.write(filepath.Join(sub, step.Name))
				if step.Command == "wrong" {
					return 1, nil
				}
				return 0, nil
			}
			err := c.runInitSteps(ctx, tr, svc, f.inst)
			assert.Equal(t, want, ran)
			return err
		}
	}
	again := func(f *freshVolume) *types.Service {
		svc := *f.svc
		svc.ID = "another"
		svc.InitSteps = []types.InitStep{f.svc.InitSteps[0], {Name: "seed", Image: "x", Command: "right"}}
		return &svc
	}
	t.Run("corrected", func(t *testing.T) {
		f, start := setup(t)
		require.Error(t, start(f.svc, "format", "seed"))
		svc := again(f)
		require.NoError(t, start(svc, "seed"))
		assert.Contains(t, f.volume().InitializedFor, initializedKey(svc, "."))
		assert.Empty(t, f.volume().Initializing)
	})
	t.Run("emptied meanwhile", func(t *testing.T) {
		f, start := setup(t)
		require.Error(t, start(f.svc, "format", "seed"))
		require.NoError(t, os.Remove(filepath.Join(f.dir, "format")))
		require.NoError(t, os.Remove(filepath.Join(f.dir, "seed")))
		require.NoError(t, start(again(f), "format", "seed"))
	})
	t.Run("one of two directories is still empty", func(t *testing.T) {
		f, start := setup(t)
		require.NoError(t, os.Mkdir(filepath.Join(f.dir, "pg"), 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(f.dir, "log"), 0o755))
		sub = "pg"
		pg := f.inst.Metadata.VolumeMounts[0]
		pg.SubPath = "pg"
		logs := pg
		logs.Name, logs.SubPath = "log", "log"
		f.inst.Metadata.VolumeMounts = []types.ResolvedVolumeMount{logs, pg}
		require.Error(t, start(f.svc, "format", "seed"))
		require.NoError(t, start(again(f), "seed"))
	})
}

// Between two attempts, somebody can put data on the volume.
func TestFreshVolume_DataAddedAfterAFailedAttempt(t *testing.T) {
	for name, tc := range map[string]struct {
		writes []string // what the failing step leaves
		then   func(f *freshVolume)
		ran    []string
	}{
		"nothing happened":           {writes: []string{"half"}, then: func(*freshVolume) {}, ran: []string{"seed"}},
		"nothing written, nor added": {then: func(*freshVolume) {}, ran: []string{"seed"}},
		"added to an untouched one":  {then: func(f *freshVolume) { f.write("backup") }},
		"added next to output":       {writes: []string{"half"}, then: func(f *freshVolume) { f.write("backup") }},
		"added to a directory of it": {writes: []string{"pg/half"}, then: func(f *freshVolume) { f.write("pg/backup") }},
		"output replaced": {writes: []string{"half"}, then: func(f *freshVolume) {
			require.NoError(f.t, os.WriteFile(filepath.Join(f.dir, "half"), []byte("y"), 0o600))
		}},
		"emptied":                     {writes: []string{"half"}, then: func(f *freshVolume) { require.NoError(f.t, os.Remove(filepath.Join(f.dir, "half"))) }, ran: []string{"format", "seed"}},
		"runed was killed in between": {writes: []string{"half"}, then: func(f *freshVolume) { f.forget() }, ran: []string{"seed"}},
		"killed, and made anew": {writes: []string{"half"}, ran: []string{"format", "seed"}, then: func(f *freshVolume) {
			f.forget()
			require.NoError(f.t, os.Remove(filepath.Join(f.dir, "half")))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			f := newFreshVolume(t, ts,
				types.InitStep{Name: "format", Image: "x", Command: "x"},
				types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
			// Two mounts of the volume must not be taken for two volumes.
			again := f.inst.Metadata.VolumeMounts[0]
			again.Name = "again"
			f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts, again)
			tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
				if step.Name == "format" {
					return 0, nil
				}
				for _, w := range tc.writes {
					f.write(w)
				}
				return 1, nil
			}
			for range 2 {
				require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			}
			tc.then(f)
			var ran []string
			tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
				ran = append(ran, step.Name)
				return 0, nil
			}
			if tc.ran != nil {
				require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
				assert.Equal(t, tc.ran, ran)
				return
			}
			// The service neither starts half initialized nor loses the data,
			// until the operator does what the message says.
			for range 2 {
				require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "volume default/data was changed")
			}
			assert.Empty(t, ran)
			steps := f.svc.InitSteps
			f.svc.InitSteps = []types.InitStep{{Name: "check", Image: "x", Command: "x", RunIf: types.RunIf{Type: types.RunIfAlways}}}
			require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			assert.Empty(t, f.volume().Initializing)
			assert.Zero(t, f.volume().InitializedFor[volumeKey(f.svc)], "only for older versions")
			f.svc.InitSteps = steps
			ran = nil
			require.NoError(t, os.RemoveAll(f.dir))
			require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
			assert.Equal(t, []string{"format", "seed"}, ran)
		})
	}
}

// An attempt can also end before its first step.
func TestFreshVolume_DataAddedAfterAnAttemptWithoutSteps(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	mounts := f.inst.Metadata.VolumeMounts
	f.inst.Metadata.VolumeMounts = append(mounts, types.ResolvedVolumeMount{Name: "gone", VolumeName: "gone", Source: t.TempDir()})
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "read volume default/gone")
	f.inst.Metadata.VolumeMounts = mounts
	f.write("backup")
	tr.InitCalls = nil
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "was changed")
	assert.Empty(t, tr.InitCalls)
}

// A backup comes with its owner and mode.
func TestFreshVolume_AClosedBackupAfterAFailedAttempt(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a directory that is closed to others")
	}
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.write("pg/backup")
	pg := filepath.Join(f.dir, "pg")
	require.NoError(t, os.Chmod(pg, 0o300))
	t.Cleanup(func() { _ = os.Chmod(pg, 0o700) })
	tr.InitCalls = nil
	for range 2 {
		require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "can't tell whether directory pg of volume default/data holds data")
	}
	require.NoError(t, os.Chmod(pg, 0o700))
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "was changed")
	assert.Empty(t, tr.InitCalls)
}

// A step that closes its directory must still be able to go on.
func TestFreshVolume_AStepClosesItsDirectory(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
	pg := filepath.Join(f.dir, "pg")
	t.Cleanup(func() { _ = os.Chmod(pg, 0o700) })
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		if step.Name == "seed" {
			return 1, nil
		}
		f.write("pg/rows")
		return 0, os.Chmod(pg, 0o300)
	}
	for range 2 {
		require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), `init step "seed"`)
	}
	assert.Len(t, tr.InitCalls, 3)
}

// Which of its mounts comes first says nothing about a volume.
func TestFreshVolume_DataAddedToAVolumeAlsoMountedReadOnly(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	ro := f.inst.Metadata.VolumeMounts[0]
	ro.Name, ro.ReadOnly = "ro", true
	f.inst.Metadata.VolumeMounts = append([]types.ResolvedVolumeMount{ro}, f.inst.Metadata.VolumeMounts...)
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.write("backup")
	tr.InitCalls = nil
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "was changed")
	assert.Empty(t, tr.InitCalls)
}

// Another service may start in one of the directories; the other goes on.
func TestFreshVolume_AnotherServiceTakesOneDirectory(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "initdb", Image: "x", Command: "x", Volumes: []string{"data"}, RestartPolicy: types.InitStepRestartNever},
		types.InitStep{Name: "logs", Image: "x", Command: "x", Volumes: []string{"log"}})
	mounts := f.inst.Metadata.VolumeMounts
	mounts[0].SubPath = "pg"
	log := mounts[0]
	log.Name, log.SubPath = "log", "log"
	f.inst.Metadata.VolumeMounts = append(mounts, log)
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.NoError(t, c.beforeMain(ctx, &types.Instance{ID: "b", Namespace: "default",
		Metadata: &types.InstanceMetadata{VolumeMounts: []types.ResolvedVolumeMount{log}}}, nil))
	f.write("log/theirs")
	tr.InitCalls, tr.InitExitCode = nil, 0
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Len(t, tr.InitCalls, 1)
	assert.Equal(t, "initdb", tr.InitCalls[0].Step.Name)
}

// Another replica's steps still write to a shared volume.
func TestFreshVolume_AnotherReplicaIsAtIt(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	v := f.volume()
	v.AccessMode = types.AccessModeRWX
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
	other := *f.inst
	other.ID, other.Name = "db-1", "db-1"
	require.NoError(t, ts.CreateInstance(ctx, &other))
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	running, err := c.beginInit(ctx, f.svc, &other)
	require.NoError(t, err)
	f.write("half")
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "non-zero exit code")
	f.write("more")
	running.stopped(ctx)
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "non-zero exit code")
	f.write("backup")
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "was changed")
}

// Once somebody was told that a step was skipped and the service has started,
// each restart of a healthy service must not tell them again.
func TestFreshVolume_WarnsOnce(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	rec := &seenEvents{}
	c.events = rec
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	f.write("rows")
	start := func(wantEvents int) {
		t.Helper()
		rec.all = nil
		require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
		assert.Len(t, rec.all, wantEvents)
		assert.Equal(t, types.InitStepStatusSkipped, f.inst.InitStates[0].Status)
	}
	start(1)
	told := f.inst.InitStates[0]
	start(0)
	assert.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[0].Reason, "the cast can look after a restart")
	assert.Equal(t, told.FinishedAt, f.inst.InitStates[0].FinishedAt)
	f.inst.InitStates = nil // a new instance
	start(0)
	assert.Empty(t, f.inst.InitStates[0].Reason)
	f.svc.InitSteps = append(f.svc.InitSteps, types.InitStep{Name: "seed", Image: "x", Command: "x"})
	start(1)
	f.svc.ID = "cast-again"
	start(2)
}

// A step doesn't run again because of what only decides how it is run.
func TestFreshVolume_ALongerTimeoutIsTheSameStep(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		if step.Name == "seed" {
			return 1, nil
		}
		return 0, nil
	}
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	step := &f.svc.InitSteps[0]
	step.Timeout, step.RestartPolicy, step.Resources = time.Minute, types.InitStepRestartNever, &types.Resources{}
	step.SecurityContext, step.RunIf = &types.SecurityContext{}, types.RunIf{Type: types.RunIfFreshVolume}
	tr.InitFunc, tr.InitCalls = nil, nil
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Len(t, tr.InitCalls, 1)
	assert.Equal(t, "seed", tr.InitCalls[0].Step.Name)
}

// A step can leave one of its volumes empty.
func TestFreshVolume_KilledAfterAStepThatLeftAVolumeEmpty(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	f.addVolume("logs", t.TempDir())
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		if step.Name == "format" {
			f.write("rows")
			return 0, nil
		}
		return 1, nil
	}
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.forget()
	tr.InitFunc, tr.InitCalls = nil, nil
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Len(t, tr.InitCalls, 1)
	assert.Equal(t, "seed", tr.InitCalls[0].Step.Name)
	assert.Contains(t, f.volume().InitializedFor, initializedKey(f.svc, "."))
}

// runed can be killed right after a step closed its directory.
func TestFreshVolume_KilledAfterAStepClosedIt(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
	_, err := c.beginInit(ctx, f.svc, f.inst)
	require.NoError(t, err)
	f.write("pg/half")
	f.lock("pg", 0)
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Len(t, tr.InitCalls, 1)
}

// The volume can be emptied while runed is down.
func TestFreshVolume_KilledAfterAStepAndEmptied(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"}, types.InitStep{Name: "seed", Image: "x", Command: "x"})
	killed, err := c.beginInit(ctx, f.svc, f.inst)
	require.NoError(t, err)
	f.write("rows")
	require.NoError(t, killed.done(ctx, f.svc.InitSteps[0]))
	require.NoError(t, os.Remove(filepath.Join(f.dir, "rows")))
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Len(t, tr.InitCalls, 2)
}

// Steps that finished in one directory say nothing about another.
func TestFreshVolume_AnotherDirectory(t *testing.T) {
	setup := func(t *testing.T, fails bool) (*freshVolume, func() (ran []string, err error)) {
		ctx, ts, tr, c := setupTestController(t)
		f := newFreshVolume(t, ts,
			types.InitStep{Name: "format", Image: "x", Command: "x"},
			types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
		f.inst.Metadata.VolumeMounts[0].SubPath = "16"
		return f, func() ([]string, error) {
			tr.InitCalls = nil
			tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
				f.write(filepath.Join(f.inst.Metadata.VolumeMounts[0].SubPath, step.Name))
				if fails && step.Name == "seed" {
					return 1, nil
				}
				return 0, nil
			}
			err := c.runInitSteps(ctx, tr, f.svc, f.inst)
			return stepNames(tr.InitCalls), err
		}
	}
	both := []string{"format", "seed"}

	t.Run("of a service that runs", func(t *testing.T) {
		f, start := setup(t, false)
		ran, err := start()
		require.NoError(t, err)
		assert.Equal(t, both, ran)
		f.inst.Metadata.VolumeMounts[0].SubPath = "17"
		ran, err = start()
		require.NoError(t, err)
		assert.Equal(t, both, ran)
		for _, sub := range []string{"16", "17"} {
			f.inst.Metadata.VolumeMounts[0].SubPath = sub
			ran, err = start()
			require.NoError(t, err)
			assert.Empty(t, ran)
			assert.Empty(t, f.inst.InitStates[0].Reason)
		}
	})
	t.Run("recorded by an older version", func(t *testing.T) {
		f, start := setup(t, false)
		v := f.volume()
		v.InitializedFor = map[string]time.Time{volumeKey(f.svc): time.Now()}
		require.NoError(t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", "data", v))
		f.write("16/rows")
		ran, err := start()
		require.NoError(t, err)
		assert.Empty(t, ran)
		assert.Empty(t, f.inst.InitStates[0].Reason, "nothing to warn about")
		f.inst.Metadata.VolumeMounts[0].SubPath = "17"
		ran, err = start()
		require.NoError(t, err)
		assert.Equal(t, both, ran)
	})
	t.Run("after a failed attempt", func(t *testing.T) {
		f, start := setup(t, true)
		for range 2 { // the second goes on with seed
			_, err := start()
			require.Error(t, err)
		}
		f.inst.Metadata.VolumeMounts[0].SubPath = "17"
		ran, err := start()
		require.Error(t, err)
		assert.Equal(t, both, ran)
		// The directory that isn't used any more is nobody's business ...
		require.NoError(t, os.RemoveAll(filepath.Join(f.dir, "16")))
		ran, err = start()
		require.ErrorContains(t, err, "non-zero exit code")
		assert.Equal(t, []string{"seed"}, ran)
		// ... until it is used again.
		f.write("16/backup")
		_, err = start()
		require.ErrorContains(t, err, "non-zero exit code")
		f.inst.Metadata.VolumeMounts[0].SubPath = "16"
		ran, err = start()
		require.ErrorContains(t, err, "was changed")
		assert.Empty(t, ran)
	})
	t.Run("around the one of a failed attempt", func(t *testing.T) {
		f, start := setup(t, true)
		_, err := start()
		require.Error(t, err)
		f.inst.Metadata.VolumeMounts[0].SubPath = ""
		for range 2 {
			ran, err := start()
			require.ErrorContains(t, err, "holds what init steps left before the end")
			assert.Empty(t, ran)
		}
		require.NoError(t, os.RemoveAll(filepath.Join(f.dir, "16")))
		ran, err := start()
		require.Error(t, err)
		assert.Equal(t, both, ran)
	})
}

func stepNames(calls []runner.InitCall) []string {
	var names []string
	for _, call := range calls {
		names = append(names, call.Step.Name)
	}
	return names
}

// A volume can be mounted twice; data in either directory counts.
func TestFreshVolume_DataAddedToTheSecondDirectory(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	log := f.inst.Metadata.VolumeMounts[0]
	log.Name, log.SubPath = "log", "log"
	f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
	f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts, log)
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.write("log/backup")
	tr.InitCalls = nil
	for range 2 {
		require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "directory log of volume default/data was changed")
	}
	assert.Empty(t, tr.InitCalls)
}

// runed was killed during a step, and the instance is made anew.
func TestFreshVolume_DataAddedAfterTheNextAttempt(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	_, err := c.beginInit(ctx, f.svc, &types.Instance{ID: "gone", Namespace: "default", Metadata: f.inst.Metadata})
	require.NoError(t, err)
	f.write("half")
	tr.InitExitCode = 1
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "non-zero exit code")
	f.write("backup")
	tr.InitCalls = nil
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "was changed")
	assert.Empty(t, tr.InitCalls)
}

// Another service may still have to initialize a volume mounted read-only.
func TestFreshVolume_AReadOnlyVolumeIsNotInitialized(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	f.inst.Metadata.VolumeMounts[0].ReadOnly = true
	f.addVolume("wal", t.TempDir())
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Len(t, tr.InitCalls, 1)
	assert.Empty(t, f.volume().InitializedFor)
}

// Without freshVolume steps, what the others write is data like any other.
func TestFreshVolume_OtherStepsWriteAfterAFailedAttempt(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	tr.InitExitCode = 1
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	steps := f.svc.InitSteps
	f.svc.InitSteps = []types.InitStep{{Name: "fetch", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever, RunIf: types.RunIf{Type: types.RunIfAlways}}}
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.write("fetched")
	f.svc.InitSteps = steps
	tr.InitCalls = nil
	for range 2 {
		require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "was changed")
	}
	assert.Empty(t, tr.InitCalls)
}

// The message has to name the directory that really is closed.
func TestClosedDir(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "a", "b"), 0o755))
	assert.Equal(t, filepath.Join(root, "a", "b"), closedDir(root, "a/b"))
	assert.Equal(t, root, closedDir(root, "."))
	if os.Geteuid() == 0 {
		t.Skip("root can read it")
	}
	require.NoError(t, os.Chmod(root, 0))
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })
	assert.Equal(t, root, closedDir(root, "a/b"))
}

// Several directories of one volume are initialized apart from each other.
func TestFreshVolume_Directories(t *testing.T) {
	older := func(f *freshVolume) {
		v := f.volume()
		v.InitializedFor = map[string]time.Time{volumeKey(f.svc): time.Now()}
		require.NoError(f.t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", "data", v))
	}
	write := func(path string) func(*freshVolume) { return func(f *freshVolume) { f.write(path) } }
	remove := func(path string) func(*freshVolume) {
		return func(f *freshVolume) { require.NoError(f.t, os.RemoveAll(filepath.Join(f.dir, path))) }
	}
	for name, attempts := range map[string][]initAttempt{
		"rollback to the old directory, then the new one again": {
			{mounts: []string{"16"}, steps: []string{"16:format"}, touch: func(f *freshVolume) { older(f); f.write("16/rows") }},
			{mounts: []string{"17"}, steps: []string{"17:format", "17:seed"}, fails: "17:seed", ran: []string{"17:format", "17:seed"}, err: "non-zero"},
			{mounts: []string{"16"}, steps: []string{"16:format"}},
			{mounts: []string{"17"}, steps: []string{"17:format", "17:seed"}, ran: []string{"17:seed"}},
		},
		"rollback to the whole volume": {
			{mounts: []string{"."}, steps: []string{".:format"}, touch: func(f *freshVolume) { older(f); f.write("rows") }},
			{mounts: []string{"17"}, steps: []string{"17:format"}, fails: "17:format", ran: []string{"17:format"}, err: "non-zero"},
			{mounts: []string{"."}, steps: []string{".:format"}},
			{mounts: []string{"17"}, steps: []string{"17:format"}, skipped: []string{"17:format"}},
		},
		"another one empty and one with data": {
			{mounts: []string{"log", "."}, steps: []string{".:prep", "log:mk"}, touch: write("rows"), ran: []string{"log:mk"}, skipped: []string{".:prep"}},
			{mounts: []string{"log", "."}, steps: []string{".:prep", "log:mk"}, touch: write("log/new")},
		},
		"a retry next to data": {
			{mounts: []string{".", "pg"}, steps: []string{".:prep", "pg:initdb"}, touch: func(f *freshVolume) { require.NoError(f.t, os.Mkdir(filepath.Join(f.dir, "pg"), 0o755)) },
				fails: "pg:initdb", ran: []string{"pg:initdb"}, err: "non-zero", skipped: []string{".:prep"}},
			{mounts: []string{".", "pg"}, steps: []string{".:prep", "pg:initdb"}, ran: []string{"pg:initdb"}, skipped: []string{".:prep"}},
		},
		"a step that was gone for a while": {
			{mounts: []string{"log", "pg"}, steps: []string{"log:mk", "pg:initdb"}, fails: "pg:initdb", ran: []string{"log:mk", "pg:initdb"}, err: "non-zero"},
			{mounts: []string{"log", "pg"}, steps: []string{"pg:initdb"}, fails: "pg:initdb", ran: []string{"pg:initdb"}, err: "non-zero"},
			{mounts: []string{"log", "pg"}, steps: []string{"log:mk", "pg:initdb"}, touch: remove("log"), ran: []string{"log:mk", "pg:initdb"}},
		},
		"one is emptied": {
			{mounts: []string{"log", "pg"}, steps: []string{"log:mk", "pg:initdb"}, fails: "pg:initdb", ran: []string{"log:mk", "pg:initdb"}, err: "non-zero"},
			{mounts: []string{"log", "pg"}, steps: []string{"log:mk", "pg:initdb"}, touch: remove("pg"), ran: []string{"pg:initdb"}},
			{mounts: []string{"log", "pg"}, steps: []string{"log:mk", "pg:initdb"}},
		},
		"one is emptied of a step that needs both": {
			{mounts: []string{"log", "pg"}, steps: []string{"*:format", "pg:seed"}, fails: "pg:seed", ran: []string{"*:format", "pg:seed"}, err: "non-zero"},
			{mounts: []string{"log", "pg"}, steps: []string{"*:format", "pg:seed"}, touch: func(f *freshVolume) { remove("pg")(f); f.write("log/half") }, err: "directory log of volume default/data was changed"},
			{mounts: []string{"log", "pg"}, steps: []string{"*:format", "pg:seed"}, touch: remove("log"), ran: []string{"*:format", "pg:seed"}},
		},
		"one inside of one with data": {
			{mounts: []string{".", "a"}, steps: []string{".:format", "a:mk"}, touch: write("pg/rows"), fails: "a:mk", ran: []string{"a:mk"}, err: "non-zero", skipped: []string{".:format"}},
			{mounts: []string{"pg"}, steps: []string{"pg:format"}, skipped: []string{"pg:format"}},
		},
		"an abandoned one that is used again": {
			{mounts: []string{"17"}, steps: []string{"17:format"}, fails: "17:format", ran: []string{"17:format"}, err: "non-zero"},
			{mounts: []string{"16"}, steps: []string{"16:format"}, ran: []string{"16:format"}},
			{mounts: []string{"17"}, steps: []string{"17:format"}, touch: write("17/backup"), err: "directory 17 of volume default/data was changed"},
		},
		"killed in another one": {
			{mounts: []string{"v1"}, steps: []string{"v1:format"}, fails: "v1:format", ran: []string{"v1:format"}, err: "non-zero"},
			{mounts: []string{"v1"}, steps: []string{"v1:format"}, touch: write("v1/backup"), err: "was changed"},
			{mounts: []string{"v2"}, steps: []string{"v2:format"}, fails: "v2:format", ran: []string{"v2:format"}, err: "non-zero"},
			{mounts: []string{"v1"}, steps: []string{"v1:format"}, touch: func(f *freshVolume) { f.forget("v2") }, err: "was changed"},
			{mounts: []string{"v2"}, steps: []string{"v2:format"}, ran: []string{"v2:format"}},
		},
		"killed, then another one is used": {
			{mounts: []string{"17"}, steps: []string{"17:format"}, fails: "17:format", ran: []string{"17:format"}, err: "non-zero"},
			{mounts: []string{"16"}, steps: []string{"16:format"}, touch: func(f *freshVolume) { f.forget("17") }, ran: []string{"16:format"}},
			{mounts: []string{"17"}, steps: []string{"17:format"}, touch: func(f *freshVolume) { remove("17")(f); f.write("17/backup") }, err: "was changed"},
		},
		"killed, then one with data is used again": {
			{mounts: []string{"16"}, steps: []string{"16:format"}, ran: []string{"16:format"}},
			{mounts: []string{"17"}, steps: []string{"17:format"}, fails: "17:format", ran: []string{"17:format"}, err: "non-zero"},
			{mounts: []string{"16"}, steps: []string{"16:format"}, touch: func(f *freshVolume) { f.forget("17") }},
			{mounts: []string{"17"}, steps: []string{"17:format"}, touch: func(f *freshVolume) { remove("17")(f); f.write("17/backup") }, err: "was changed"},
		},
		"emptied as told, and one inside left empty": {
			{mounts: []string{"."}, steps: []string{".:format"}, touch: write("rows"), skipped: []string{".:format"}},
			{mounts: []string{"pg"}, steps: []string{"-pg:format"}, touch: func(f *freshVolume) {
				remove("rows")(f)
				require.NoError(f.t, os.Mkdir(filepath.Join(f.dir, "pg"), 0o755))
			}, fails: "-pg:format", ran: []string{"-pg:format"}, err: "non-zero"},
			{mounts: []string{"."}, steps: []string{".:format"}, skipped: []string{".:format"}},
		},
		"emptied as told, and closed by a step on the whole volume": {
			{mounts: []string{"pg"}, steps: []string{"pg:format"}, touch: write("pg/rows"), skipped: []string{"pg:format"}},
			{mounts: []string{"."}, steps: []string{".:format"}, touch: remove("pg"), fails: ".:format", ran: []string{".:format"}, err: "non-zero"},
			{mounts: []string{"pg"}, steps: []string{"pg:format"}, touch: func(f *freshVolume) { f.write("pg/half"); f.lock("pg", 0o300) }, err: "can't tell"},
		},
		"nothing written in the wrong one": {
			{mounts: []string{"typo"}, steps: []string{"-typo:format"}, touch: write("rows"), fails: "-typo:format", ran: []string{"-typo:format"}, err: "non-zero"},
			{mounts: []string{"."}, steps: []string{".:format"}, skipped: []string{".:format"}},
		},
		"killed in the wrong one": {
			{mounts: []string{"typo"}, steps: []string{"-typo:format"}, fails: "-typo:format", ran: []string{"-typo:format"}, err: "non-zero"},
			{mounts: []string{"."}, steps: []string{".:format"}, touch: func(f *freshVolume) { f.write("typo/half"); f.forget("typo") }, err: "holds what init steps left"},
		},
		"emptied as told, then left half initialized": {
			{mounts: []string{"pg"}, steps: []string{"pg:format"}, touch: write("pg/rows"), skipped: []string{"pg:format"}},
			{mounts: []string{"pg"}, steps: []string{"pg:format"}, touch: remove("pg"), fails: "pg:format", ran: []string{"pg:format"}, err: "non-zero"},
			{mounts: []string{"pg"}},
			{mounts: []string{"pg"}, steps: []string{"pg:format"}, skipped: []string{"pg:format"}},
		},
		"emptied, and the directory to mount made": {
			{mounts: []string{"."}, steps: []string{".:format"}, fails: ".:format", ran: []string{".:format"}, err: "non-zero"},
			{mounts: []string{"pg"}, steps: []string{"pg:format"}, ran: []string{"pg:format"},
				touch: func(f *freshVolume) {
					remove(".:format")(f)
					require.NoError(f.t, os.Mkdir(filepath.Join(f.dir, "pg"), 0o755))
				}},
		},
		"two since an older version, one empty": {
			{mounts: []string{"pg", "log"}, steps: []string{"*:format"}, touch: func(f *freshVolume) { older(f); f.write("pg/rows") }, skipped: []string{"*:format"}},
			{mounts: []string{"pg", "log"}, steps: []string{"*:format"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			rec := &seenEvents{}
			c.events = rec
			f := newFreshVolume(t, ts, types.InitStep{Name: "x", Image: "x", Command: "x"})
			mount := f.inst.Metadata.VolumeMounts[0]
			for i, at := range attempts {
				tr.InitCalls, rec.all, f.inst.InitStates = nil, nil, nil
				at.prepare(f, mount)
				tr.InitFunc = at.run(f)
				err := c.runInitSteps(ctx, tr, f.svc, f.inst)
				if at.err == "" {
					require.NoError(t, err, "attempt %d", i)
				} else {
					require.ErrorContains(t, err, at.err, "attempt %d", i)
				}
				assert.Equal(t, at.ran, stepNames(tr.InitCalls), "attempt %d", i)
				assert.Equal(t, at.skipped, warnedAbout(f.inst), "attempt %d", i)
				assert.Len(t, rec.all, len(at.skipped), "attempt %d", i)
			}
		})
	}
}

type initAttempt struct {
	mounts  []string // directories, which are also the mounts' names
	steps   []string // "<mount>:<name>", or "*:<name>" for all mounts; "-" writes nothing
	fails   string
	touch   func(f *freshVolume)
	ran     []string
	err     string
	skipped []string // with a warning
}

func (at initAttempt) prepare(f *freshVolume, mount types.ResolvedVolumeMount) {
	f.inst.Metadata.VolumeMounts, f.svc.InitSteps = nil, nil
	for _, dir := range at.mounts {
		mount.Name, mount.SubPath = dir, dir
		f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts, mount)
	}
	for _, name := range at.steps {
		step := types.InitStep{Name: name, Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever}
		if dir, _, _ := strings.Cut(strings.TrimPrefix(name, "-"), ":"); dir != "*" {
			step.Volumes = []string{dir}
		}
		f.svc.InitSteps = append(f.svc.InitSteps, step)
	}
	if at.touch != nil {
		at.touch(f)
	}
}

func (at initAttempt) run(f *freshVolume) func(int, types.InitStep) (int, error) {
	return func(_ int, step types.InitStep) (int, error) {
		if dir, _, _ := strings.Cut(step.Name, ":"); dir != "*" && dir[0] != '-' {
			f.write(filepath.Join(dir, step.Name))
		}
		if step.Name == at.fails {
			return 1, nil
		}
		return 0, nil
	}
}

func warnedAbout(inst *types.Instance) []string {
	var steps []string
	for _, st := range inst.InitStates {
		if st.Reason == types.InitStepReasonVolumeInUse {
			steps = append(steps, st.Name)
		}
	}
	return steps
}

// A step that had run on one volume must not leave a new one out.
func TestFreshVolume_ANewVolumeInTheCorrectedCast(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		f.write("rows")
		if step.Name == "seed" {
			return 1, nil
		}
		return 0, nil
	}
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.addVolume("wal", t.TempDir())
	tr.InitFunc, tr.InitCalls = nil, nil
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), `holds what init step "format" left there, but the step hasn't run on volume default/wal`)
	assert.Empty(t, tr.InitCalls)
	require.NoError(t, os.Remove(filepath.Join(f.dir, "rows")))
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Len(t, tr.InitCalls, 2)
}

// A step can finish on a volume that the service may then also write to.
func TestFreshVolume_NoLongerReadOnly(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	f.write("theirs")
	f.inst.Metadata.VolumeMounts[0].ReadOnly = true
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) { return len(step.Name) % 2, nil }
	f.svc.InitSteps[1].Name = "check"
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, []string{"format", "check", "check"}, stepNames(tr.InitCalls))
	f.inst.Metadata.VolumeMounts[0].ReadOnly = false
	tr.InitCalls = nil
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Empty(t, tr.InitCalls)
	assert.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[1].Reason)
}

func TestStillInitializing(t *testing.T) {
	begun := map[string]types.VolumeInit{
		"default/db":  {Dirs: map[string]types.DirInit{"pg": {}, "log": {}}},
		"default/web": {Dirs: map[string]types.DirInit{"pg/x": {}}},
	}
	dirs := func(sub string, readOnly bool) map[string][]string {
		m := &initMount{ResolvedVolumeMount: types.ResolvedVolumeMount{SubPath: sub, ReadOnly: readOnly}}
		got := map[string][]string{}
		for key, init := range stillInitializing(begun, "default/db", m) {
			got[key] = slices.Sorted(maps.Keys(init.Dirs))
		}
		return got
	}
	assert.Equal(t, map[string][]string{"default/db": {"log"}}, dirs("pg", false))
	assert.Equal(t, map[string][]string{"default/db": {"log"}, "default/web": {"pg/x"}}, dirs("pg", true))
	assert.Empty(t, dirs("", false))
	assert.Len(t, dirs("other", false), 2)
	assert.Len(t, begun["default/db"].Dirs, 2, "the stored record is shared")
}

// addVolume mounts another volume.
func (f *freshVolume) addVolume(name, dir string) {
	require.NoError(f.t, f.ts.Create(context.Background(), types.ResourceTypeVolume, "default", name, &types.Volume{ID: name, Name: name, Namespace: "default"}))
	f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts,
		types.ResolvedVolumeMount{Name: name, VolumeName: name, VolumeNamespace: "default", Source: dir})
}

// A database closes its directory each time it starts. That must not keep the
// service from starting again. But somebody can have emptied the directory, as
// the first warning said, so each start on an unread one warns.
func TestFreshVolume_AServiceClosesItsDirectory(t *testing.T) {
	initdb := types.InitStep{Name: "initdb", Image: "x", Command: "x", Volumes: []string{"pg"}}
	both := types.InitStep{Name: "warm", Image: "x", Command: "x", Volumes: []string{"pg", "cache"}}
	for name, tc := range map[string]struct {
		steps  []types.InitStep
		holds  []string
		older  bool
		events int
	}{
		"initialized":                          {steps: []types.InitStep{initdb}},
		"with data from before":                {steps: []types.InitStep{initdb}, holds: []string{"pg/rows"}, events: 3},
		"next to another with data":            {steps: []types.InitStep{initdb, both}, holds: []string{"cache/rows"}, events: 5},
		"older version":                        {steps: []types.InitStep{both}, holds: []string{"pg/rows", "cache/rows"}, older: true},
		"older version, next to an empty one":  {steps: []types.InitStep{both}, holds: []string{"pg/rows"}, older: true, events: 1},
		"older version, one mounted read-only": {steps: []types.InitStep{{Name: "all", Image: "x", Command: "x"}}, holds: []string{"pg/rows"}, older: true, events: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			rec := &seenEvents{}
			c.events = rec
			f := newFreshVolume(t, ts, tc.steps...)
			mount := f.inst.Metadata.VolumeMounts[0]
			f.inst.Metadata.VolumeMounts = nil
			for _, dir := range []string{"pg", "cache", "conf"} {
				mount.Name, mount.SubPath, mount.ReadOnly = dir, dir, dir == "conf"
				f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts, mount)
			}
			for _, file := range tc.holds {
				f.write(file)
			}
			if tc.older {
				v := f.volume()
				v.InitializedFor = map[string]time.Time{volumeKey(f.svc): time.Now()}
				require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
				f.lock("pg", 0o300)
			}
			for range 3 {
				require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
				f.inst.InitStates = nil
				f.write("pg/rows")
				f.lock("pg", 0o300)
			}
			assert.Len(t, rec.all, tc.events)
		})
	}
}

// What a step did next to a read-only mount says nothing about the same
// directory mounted to be written.
func TestFreshVolume_MountedTwiceOnceReadOnly(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "check", Image: "x", Command: "x", Volumes: []string{"ro"}},
		types.InitStep{Name: "format", Image: "x", Command: "x"})
	ro := f.inst.Metadata.VolumeMounts[0]
	ro.Name, ro.ReadOnly = "ro", true
	f.inst.Metadata.VolumeMounts = append([]types.ResolvedVolumeMount{ro}, f.inst.Metadata.VolumeMounts...)
	f.write("rows")
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, []string{"check"}, stepNames(tr.InitCalls))
	require.NoError(t, os.Remove(filepath.Join(f.dir, "rows")))
	tr.InitCalls = nil
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Contains(t, stepNames(tr.InitCalls), "format")
}

// Two mounts of one directory have one record of what was reported.
func TestFreshVolume_MountedTwiceWarnsOnce(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	rec := &seenEvents{}
	c.events = rec
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "s1", Image: "x", Command: "x", Volumes: []string{"a"}},
		types.InitStep{Name: "s2", Image: "x", Command: "x", Volumes: []string{"b", "cache"}})
	mount := f.inst.Metadata.VolumeMounts[0]
	f.inst.Metadata.VolumeMounts = nil
	for name, dir := range map[string]string{"a": "pg", "b": "pg", "cache": "cache"} {
		mount.Name, mount.SubPath = name, dir
		f.inst.Metadata.VolumeMounts = append(f.inst.Metadata.VolumeMounts, mount)
	}
	f.write("cache/rows")
	for range 3 {
		require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
		f.inst.InitStates = nil
		f.write("pg/rows")
	}
	assert.Len(t, rec.all, 1)
}

// Another instance's step is writing to a directory inside of what this one
// mounts: that isn't data from before, and the step hasn't been killed.
func TestFreshVolume_AnotherInstanceIsInitializing(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	other := &types.Instance{ID: "db-1", Name: "db-1", Namespace: "default", ServiceID: f.svc.ID, ServiceName: "db", Status: types.InstanceStatusInitializing}
	require.NoError(t, ts.Create(ctx, types.ResourceTypeInstance, "default", other.ID, other))
	v := f.volume()
	v.Initializing = map[string]types.VolumeInit{"default/db": {Dirs: map[string]types.DirInit{"pg": {Left: nothingLeft, Running: []string{"db-1"}}}}}
	require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
	f.write("pg/half")
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "holds what init steps left")
	assert.Equal(t, []string{"db-1"}, f.volume().Initializing["default/db"].Dirs["pg"].Running)
}

// forget makes the record what it is while a step runs.
func (f *freshVolume) forget(only ...string) {
	v := f.volume()
	for key, begun := range v.Initializing {
		for sub, dir := range begun.Dirs {
			if len(only) > 0 && !slices.Contains(only, sub) {
				continue
			}
			dir.Running = []string{f.inst.ID}
			begun.Dirs[sub] = dir
		}
		v.Initializing[key] = begun
	}
	require.NoError(f.t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", "data", v))
}

// A volume that isn't initialized must not go unnoticed because another is.
func TestFreshVolume_ANewVolumeNextToAnInitializedOne(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.write("rows")
	wal := t.TempDir()
	f.addVolume("wal", wal)
	tr.InitCalls = nil
	for range 2 {
		require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
		assert.Empty(t, tr.InitCalls)
		assert.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[0].Reason)
		assert.Contains(t, f.inst.InitStates[0].Message, "volume default/wal isn't marked as initialized, but volume default/data already is")
	}
	var v types.Volume
	require.NoError(t, ts.Get(ctx, types.ResourceTypeVolume, "default", "wal", &v))
	assert.Contains(t, v.InitializedFor, volumeKey(f.svc), "the service writes there now, so an older version must not run a step on it")
	// Emptying it wouldn't help, so the message must not say so.
	require.NoError(t, os.WriteFile(filepath.Join(wal, "rows"), nil, 0o600))
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Contains(t, f.inst.InitStates[0].Message, "volume default/wal isn't marked")
	assert.NotContains(t, f.inst.InitStates[0].Message, "empty")
	require.NoError(t, os.Remove(filepath.Join(wal, "rows")))
	f.svc.InitSteps = append(f.svc.InitSteps, types.InitStep{Name: "wal", Image: "x", Command: "x", Volumes: []string{"wal"}})
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Len(t, tr.InitCalls, 1)
	assert.Equal(t, "wal", tr.InitCalls[0].Step.Name)
}

// After some steps finished and others were skipped, the advice to empty the
// volume must still work.
func TestFreshVolume_ASkippedStepLeavesItUninitialized(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x", Volumes: []string{"data"}},
		types.InitStep{Name: "seed", Image: "x", Command: "x"})
	wal := filepath.Join(t.TempDir(), "wal")
	require.NoError(t, os.MkdirAll(filepath.Join(wal, "rows"), 0o755))
	f.addVolume("wal", wal)
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.Len(t, tr.InitCalls, 1, "seed is skipped")
	assert.Contains(t, f.inst.InitStates[1].Message, "empty everything it uses first: volume default/data, volume default/wal")
	assert.True(t, f.volume().InitializedFor[volumeKey(f.svc)].IsZero())
	assert.NotContains(t, f.volume().InitializedFor, initializedKey(f.svc, "."))
	require.NoError(t, os.Remove(filepath.Join(wal, "rows")))
	tr.InitCalls = nil
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Len(t, tr.InitCalls, 2)
}

// The corrected cast can bring another step under the name of one that finished.
func TestFreshVolume_AnotherStepOfTheSameName(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x", Args: []string{"wrong"}},
		types.InitStep{Name: "seed", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) { return len(step.Args) - 1, nil }
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.svc.InitSteps[0].Args, f.svc.InitSteps[1].Args = []string{"right"}, []string{"right"}
	tr.InitCalls = nil
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Len(t, tr.InitCalls, 2)
}

// What a step did is worth nothing if the main container starts without the
// record: the service's data would look like the step's.
func TestFreshVolume_TheServiceWaitsForTheEnd(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts,
		types.InitStep{Name: "format", Image: "x", Command: "x"},
		types.InitStep{Name: "check", Image: "x", Command: "x", RunIf: types.RunIf{Type: types.RunIfAlways}})
	broken := &brokenVolumes{Store: ts}
	c.store = broken
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		broken.now = step.Name == "check"
		return 0, nil
	}
	require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "record on volume default/data that the service starts")
	assert.Equal(t, types.InstanceStatusFailed, f.inst.Status)
}

type brokenVolumes struct {
	store.Store
	now bool
}

func (s *brokenVolumes) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target any, mutate func() error, opts ...store.UpdateOption) error {
	if s.now && rt == types.ResourceTypeVolume {
		return errors.New("disk full")
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// A step can fail because the start was cancelled. Data that someone adds after
// that must not look like the step's.
func TestFreshVolume_DataAddedAfterACancelledStart(t *testing.T) {
	_, ts, tr, c := setupTestController(t)
	c.store = untilCancelled{ts}
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
	ctx, cancel := context.WithCancel(context.Background())
	tr.InitFunc = func(int, types.InitStep) (int, error) {
		f.write("half")
		cancel()
		return 1, nil
	}
	require.Error(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	f.write("backup")
	tr.InitCalls = nil
	require.ErrorContains(t, c.runInitSteps(context.Background(), tr, f.svc, f.inst), "volume default/data was changed")
	assert.Empty(t, tr.InitCalls)
}

// untilCancelled is a store that refuses to write once it is cancelled.
type untilCancelled struct{ store.Store }

func (s untilCancelled) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target any, mutate func() error, opts ...store.UpdateOption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// The service may be running on a volume that was never initialized.
func TestFreshVolume_WarnsAboutASkippedStep(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	seen := &seenEvents{}
	c.events = seen
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, types.InitStepStatusSkipped, f.inst.InitStates[0].Status)
	assert.Empty(t, f.inst.InitStates[0].Reason, "an initialized volume is nothing to warn about")

	again := *f.svc
	again.ID = "another"
	f.write("rows")
	before := time.Now()
	require.NoError(t, c.runInitSteps(ctx, tr, &again, f.inst))
	assert.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[0].Reason)
	assert.False(t, f.inst.InitStates[0].FinishedAt.Before(before))
	require.Len(t, seen.all, 1)
	assert.Equal(t, "InitStepSkipped", seen.all[0].Reason)
	assert.Equal(t, types.EventLevelWarn, seen.all[0].Level)
	assert.Contains(t, seen.all[0].Message, "default/data already holds data")
}

type seenEvents struct {
	events.EventLog
	all []types.Event
}

func (s *seenEvents) Emit(_ context.Context, e types.Event) error {
	s.all = append(s.all, e)
	return nil
}

func (f *freshVolume) lock(path string, mode os.FileMode) {
	if os.Geteuid() == 0 {
		f.t.Skip("root can read it")
	}
	dir := filepath.Join(f.dir, path)
	require.NoError(f.t, os.Chmod(dir, mode))
	f.t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
}

func (f *freshVolume) mode() os.FileMode {
	info, err := os.Stat(f.dir)
	require.NoError(f.t, err)
	return info.Mode().Perm()
}

// fsUser, fsGroup and fsMode can lock runed out of a volume, and so can a
// database. That must neither stop a first initialization nor hide data.
func TestFreshVolume_ALockedVolume(t *testing.T) {
	step := types.InitStep{Name: "format", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever}
	for name, tc := range map[string]struct {
		holds string
		mode  types.AccessMode
		runs  int
	}{
		"new":                 {runs: 1},
		"new and shared":      {mode: types.AccessModeRWX, runs: 1},
		"with data":           {holds: "rows"},
		"with data in a path": {holds: "pg/rows"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			f := newFreshVolume(t, ts, step)
			v := f.volume()
			v.AccessMode = tc.mode
			require.NoError(t, ts.Update(ctx, types.ResourceTypeVolume, "default", "data", v))
			f.svc.Volumes = []types.VolumeMount{{Name: "data", FSMode: "0300"}}
			if tc.holds != "" {
				f.write(tc.holds)
				f.inst.Metadata.VolumeMounts[0].SubPath = filepath.Dir(tc.holds)
				f.lock(".", 0o300)
			}
			tr.InitFunc = func(int, types.InitStep) (int, error) {
				assert.Equal(t, os.FileMode(0o300), f.mode())
				return 1, nil
			}
			for range 2 { // the second start finds it locked
				err := c.runInitSteps(ctx, tr, f.svc, f.inst)
				assert.Equal(t, tc.runs > 0, err != nil, "%v", err)
				assert.Equal(t, os.FileMode(0o300), f.mode())
			}
			assert.Len(t, tr.InitCalls, 2*tc.runs)
		})
	}
}

func TestFreshVolume_ALookLeavesNoTrace(t *testing.T) {
	_, ts, _, _ := setupTestController(t)
	f := newFreshVolume(t, ts)
	f.write("rows")
	f.lock(".", 0o300)
	groups, err := os.Getgroups()
	require.NoError(t, err)
	for _, gid := range groups {
		require.NoError(t, os.Chown(f.dir, -1, gid))
		got, err := lookInside(&initMount{ResolvedVolumeMount: f.inst.Metadata.VolumeMounts[0]})
		require.NoError(t, err)
		assert.Len(t, got, 1)
		assert.Equal(t, os.FileMode(0o300), f.mode())
		info, err := os.Stat(f.dir)
		require.NoError(t, err)
		_, now, _ := unixOwner(info)
		assert.Equal(t, gid, now)
	}
}

func TestVolumeOwnership_WithoutInitSteps(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts)
	f.svc.Volumes = []types.VolumeMount{{Name: "data", FSMode: "0711"}}
	require.NoError(t, c.runInitSteps(ctx, tr, f.svc, f.inst))
	assert.Equal(t, os.FileMode(0o711), f.mode())
}

// If runed can't tell, running the step could erase data and skipping it could
// leave the volume uninitialized.
func TestFreshVolume_AVolumeItCannotRead(t *testing.T) {
	step := types.InitStep{Name: "format", Image: "x", Command: "x", Volumes: []string{"data"}}
	setup := func(t *testing.T, step types.InitStep) (f *freshVolume, start func() error, calls func() int) {
		ctx, ts, tr, c := setupTestController(t)
		f = newFreshVolume(t, ts, step)
		f.write("pg/rows")
		f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
		f.lock("pg", 0)
		return f, func() error { return c.runInitSteps(ctx, tr, f.svc, f.inst) }, func() int { return len(tr.InitCalls) }
	}
	t.Run("stops the service", func(t *testing.T) {
		f, start, calls := setup(t, step)
		err := start()
		require.ErrorContains(t, err, "can't tell whether directory pg of volume default/data holds data")
		require.ErrorContains(t, err, filepath.Join(f.dir, "pg"))
		assert.Equal(t, types.InstanceStatusFailed, f.inst.Status)
		f.lock("pg", 0o705)
		require.NoError(t, start())
		assert.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[0].Reason)
		assert.Zero(t, calls())
	})
	t.Run("that no freshVolume step uses", func(t *testing.T) {
		always := step
		always.RunIf.Type = types.RunIfAlways
		_, start, calls := setup(t, always)
		require.NoError(t, start())
		assert.Equal(t, 1, calls())
	})
	t.Run("shared, next to a writer", func(t *testing.T) {
		f, start, calls := setup(t, step)
		v := f.volume()
		v.AccessMode, v.BoundNode = types.AccessModeRWX, "n"
		require.NoError(t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", "data", v))
		require.ErrorContains(t, start(), "can't tell")
		require.NoError(t, f.ts.CreateInstance(context.Background(), &types.Instance{ID: "web-0", Name: "web-0", Namespace: "default",
			NodeID: "n", Status: types.InstanceStatusRunning, Metadata: f.inst.Metadata}))
		require.NoError(t, start())
		assert.Contains(t, f.inst.InitStates[0].Message, "is in use by default/web-0")
		assert.Zero(t, calls())
	})
	// A shared volume is looked at again before each step, when fsMode has
	// locked it again.
	t.Run("shared, let in once", func(t *testing.T) {
		f, start, calls := setup(t, step)
		v := f.volume()
		v.AccessMode = types.AccessModeRWX
		require.NoError(t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", "data", v))
		f.inst.Metadata.VolumeMounts[0].SubPath = ""
		f.svc.Volumes = []types.VolumeMount{{Name: "data", FSMode: "0300"}}
		f.lock(".", 0o300)
		require.ErrorContains(t, start(), "can't tell")
		f.lock(".", 0o705)
		require.NoError(t, start())
		assert.Equal(t, os.FileMode(0o300), f.mode())
		assert.Zero(t, calls())
	})
}

// cancelStore does nothing for a context that has ended, and ends it once a
// volume is read.
type cancelStore struct {
	store.Store
	cancel context.CancelFunc
}

func (s *cancelStore) Get(ctx context.Context, kind types.ResourceType, ns, name string, into any) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if kind == types.ResourceTypeVolume {
		defer s.cancel()
	}
	return s.Store.Get(ctx, kind, ns, name, into)
}

func (s *cancelStore) UpdateFunc(ctx context.Context, kind types.ResourceType, ns, name string, into any, mutate func() error, opts ...store.UpdateOption) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return s.Store.UpdateFunc(ctx, kind, ns, name, into, mutate, opts...)
}

// runed can be stopped, for a downgrade, while it looks at the volume.
func TestFreshVolume_AnOlderVersionSkipsItAfterACancelledStart(t *testing.T) {
	ctx, ts, tr, c := setupTestController(t)
	f := newFreshVolume(t, ts, types.InitStep{Name: "format", Image: "x", Command: "x"})
	f.write("rows")
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.store = &cancelStore{Store: ts, cancel: cancel}
	require.ErrorIs(t, c.runInitSteps(ctx, tr, f.svc, f.inst), context.Canceled)
	assert.Contains(t, f.volume().InitializedFor, volumeKey(f.svc))
	assert.Empty(t, tr.InitCalls)
}

// People go back to an older version when a service doesn't start. That one
// skips the steps on any volume with the plain key.
func TestFreshVolume_AnOlderVersionSkipsItAfterARefusal(t *testing.T) {
	step := types.InitStep{Name: "format", Image: "x", Command: "x", Volumes: []string{"data"}}
	second := types.InitStep{Name: "fails", Image: "x", Command: "x", Volumes: []string{"wal"}, RestartPolicy: types.InitStepRestartNever}
	key := func(f *freshVolume, name string) (at time.Time, ok bool) {
		var v types.Volume
		require.NoError(t, f.ts.Get(context.Background(), types.ResourceTypeVolume, "default", name, &v))
		at, ok = v.InitializedFor[volumeKey(f.svc)]
		return at, ok
	}
	t.Run("a closed directory", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step)
		f.write("pg/rows")
		f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
		f.lock("pg", 0)
		for range 2 {
			require.ErrorContains(t, start(), "can't tell")
			at, ok := key(f, "data")
			assert.True(t, ok)
			assert.Zero(t, at)
		}
		f.lock("pg", 0o750)
		require.NoError(t, start())
		assert.Equal(t, types.InitStepReasonVolumeInUse, f.inst.InitStates[0].Reason, "the key doesn't say it was initialized")
		require.NoError(t, os.Remove(filepath.Join(f.dir, "pg", "rows")))
		require.NoError(t, start())
		assert.Equal(t, []string{"format"}, calls())
	})
	t.Run("data next to what a step left", func(t *testing.T) {
		f, start, calls := newFileMissing(t, types.InitStep{Name: "fails", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever})
		require.Error(t, start())
		_, ok := key(f, "data")
		require.False(t, ok, "it has to run again, also there")
		f.write("rows")
		require.ErrorContains(t, start(), "was changed after its init steps stopped")
		_, ok = key(f, "data")
		assert.True(t, ok)
		require.NoError(t, os.Remove(filepath.Join(f.dir, "rows")))
		calls()
		require.Error(t, start())
		assert.Equal(t, []string{"fails"}, calls(), "it still runs once the directory is as it was")
	})
	for name, tc := range map[string]struct {
		holds     string
		shared    bool
		protected bool
	}{
		"another one with data":       {holds: "rows", protected: true},
		"another one that is empty":   {},
		"another one closed and full": {holds: "closed/rows", protected: true},
		"another one that is shared":  {shared: true, protected: true}, // and closed, so nobody knows
	} {
		t.Run(name, func(t *testing.T) {
			f, start, calls := newFileMissing(t, step, second)
			wal := t.TempDir()
			f.addVolume("wal", wal)
			if tc.holds != "" {
				require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(wal, tc.holds)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(wal, tc.holds), nil, 0o600))
			}
			if filepath.Dir(tc.holds) == "closed" {
				f.inst.Metadata.VolumeMounts[1].SubPath = "closed"
				require.NoError(t, os.Chmod(filepath.Join(wal, "closed"), 0))
				t.Cleanup(func() { _ = os.Chmod(filepath.Join(wal, "closed"), 0o700) })
			}
			if tc.shared {
				var v types.Volume
				require.NoError(t, f.ts.Get(context.Background(), types.ResourceTypeVolume, "default", "wal", &v))
				v.AccessMode = types.AccessModeRWX
				require.NoError(t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", "wal", &v))
				require.NoError(t, os.Chmod(wal, 0o200))
				t.Cleanup(func() { _ = os.Chmod(wal, 0o700) })
			}
			f.write("pg/rows")
			f.inst.Metadata.VolumeMounts[0].SubPath = "pg"
			f.lock("pg", 0)
			require.ErrorContains(t, start(), "can't tell")
			_, ok := key(f, "wal")
			assert.Equal(t, tc.protected, ok)
			assert.Empty(t, calls())
		})
	}
	t.Run("another one with only what its step left", func(t *testing.T) {
		f, start, _ := newFileMissing(t, step, second)
		wal := t.TempDir()
		f.addVolume("wal", wal)
		require.Error(t, start())
		_, ok := key(f, "data")
		require.False(t, ok)
		f.write("pg/rows")
		f.lock("pg", 0)
		require.ErrorContains(t, start(), "was changed after")
		_, ok = key(f, "data")
		assert.True(t, ok)
		_, ok = key(f, "wal")
		assert.False(t, ok, "its step still has to finish, also there")
	})
}

// fsMode closes the volume again at each start, so opening it wouldn't help.
func TestInit_NamesTheClosedDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		step    types.InitStep
		subPath string
	}{
		"freshVolume": {step: types.InitStep{Name: "format", Image: "x", Command: "x"}, subPath: "pg"},
		"fileMissing": {step: initdb},
	} {
		t.Run(name, func(t *testing.T) {
			f, start, calls := newFileMissing(t, tc.step)
			f.write("pg/PG_VERSION")
			f.inst.Metadata.VolumeMounts[0].SubPath = tc.subPath
			f.svc.Volumes = []types.VolumeMount{{Name: "data", FSMode: "0200"}}
			f.lock("pg", 0)
			f.lock(".", 0o200)
			for range 2 {
				require.ErrorContains(t, start(), "isn't allowed to read "+filepath.Join(f.dir, "pg")+". ")
				require.Equal(t, os.FileMode(0o200), f.mode())
			}
			require.NoError(t, os.Chmod(f.dir, 0o700))
			f.lock("pg", 0o750)
			require.NoError(t, os.Chmod(f.dir, 0o200))
			require.NoError(t, start())
			assert.Empty(t, calls())
		})
	}
}
