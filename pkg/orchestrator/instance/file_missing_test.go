package instance

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var initdb = types.InitStep{Name: "initdb", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever,
	RunIf: types.RunIf{Type: types.RunIfFileMissing, Path: "/data/pg/PG_VERSION"}}

func newFileMissing(t *testing.T, steps ...types.InitStep) (f *freshVolume, start func() error, calls func() []string) {
	ctx, ts, tr, c := setupTestController(t)
	if len(steps) == 0 {
		steps = []types.InitStep{initdb}
	}
	f = newFreshVolume(t, ts, steps...)
	tr.InitFunc = func(_ int, step types.InitStep) (int, error) {
		switch step.Name {
		case "mkdir":
			require.NoError(t, os.MkdirAll(filepath.Join(f.dir, "pg"), 0o755))
			f.lock("pg", 0)
		case "restore":
			f.write("pg/PG_VERSION")
			f.lock("pg", 0)
		case "fails":
			for _, m := range f.inst.Metadata.VolumeMounts {
				if m.Name == "wal" {
					require.NoError(t, os.WriteFile(filepath.Join(m.Source, "half"), nil, 0o600))
				}
			}
			return 1, nil
		}
		return 0, nil
	}
	start = func() error { return c.runInitSteps(ctx, tr, f.svc, f.inst) }
	calls = func() []string { names := stepNames(tr.InitCalls); tr.InitCalls = nil; return names }
	return f, start, calls
}

func (f *freshVolume) change(change func(v *types.Volume)) {
	v := f.volume()
	change(v)
	require.NoError(f.t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", "data", v))
}

// Postgres closes its directory to others, runed included.
func TestFileMissing_InAClosedDirectory(t *testing.T) {
	t.Run("without a record", func(t *testing.T) {
		f, start, calls := newFileMissing(t)
		f.write("pg/PG_VERSION")
		f.lock("pg", 0)
		for range 2 {
			err := start()
			require.ErrorContains(t, err, "can't tell whether /data/pg/PG_VERSION exists in volume default/data")
			require.ErrorContains(t, err, "&& chmod g+rx "+filepath.Join(f.dir, "pg"))
			assert.Equal(t, types.InstanceStatusFailed, f.inst.Status)
		}
		f.lock("pg", 0o750)
		require.NoError(t, start())
		f.lock("pg", 0)
		require.NoError(t, start(), "it was seen")
		assert.Empty(t, calls())
	})
	t.Run("that the step initialized", func(t *testing.T) {
		f, start, calls := newFileMissing(t)
		require.NoError(t, start())
		require.Equal(t, []string{"initdb"}, calls())
		f.write("pg/PG_VERSION")
		f.lock("pg", 0)
		require.NoError(t, start())
		assert.Empty(t, calls())
		assert.Contains(t, f.inst.InitStates[0].Message, "was initialized before")

		f.svc.ID = "cast-again"
		require.ErrorContains(t, start(), "can't tell")
		assert.Empty(t, calls())
	})
	t.Run("initialized by an older version", func(t *testing.T) {
		ctx, ts, tr, c := setupTestController(t)
		seen := &seenEvents{}
		c.events = seen
		f := newFreshVolume(t, ts, initdb)
		start := func() error { return c.runInitSteps(ctx, tr, f.svc, f.inst) }
		f.write("pg/PG_VERSION")
		f.lock("pg", 0)
		f.change(func(v *types.Volume) {
			v.InitializedFor = map[string]time.Time{volumeKey(f.svc): time.Now()}
		})
		require.NoError(t, start())
		require.Len(t, seen.all, 1)
		assert.Contains(t, seen.all[0].Message, "can't look for /data/pg/PG_VERSION in volume default/data")
		f.change(func(v *types.Volume) { delete(v.InitializedFor, volumeKey(f.svc)) })
		require.NoError(t, start(), "it is recorded for itself now")
		assert.Len(t, seen.all, 1)
		assert.Empty(t, tr.InitCalls)
	})
	t.Run("that an older version must leave alone", func(t *testing.T) {
		f, start, calls := newFileMissing(t)
		f.write("pg/PG_VERSION")
		f.lock("pg", 0)
		f.change(func(v *types.Volume) { keepFromOlder(v, f.svc) })
		require.ErrorContains(t, start(), "can't tell")
		assert.Empty(t, calls())
	})
	t.Run("after a step that failed", func(t *testing.T) {
		f, start, calls := newFileMissing(t, types.InitStep{Name: "fails", Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever,
			RunIf: types.RunIf{Type: types.RunIfFileMissing, Path: "/data/pg/PG_VERSION"}})
		require.Error(t, start())
		require.Equal(t, []string{"fails"}, calls())
		f.write("pg/PG_VERSION")
		f.lock("pg", 0)
		require.ErrorContains(t, start(), "can't tell")
		assert.Empty(t, calls())
	})
}

// fsMode closes the volume itself, also a new one.
func TestFileMissing_OnALockedVolume(t *testing.T) {
	for name, shared := range map[string]bool{"of its own": false, "shared": true} {
		t.Run(name, func(t *testing.T) {
			f, start, calls := newFileMissing(t)
			f.change(func(v *types.Volume) {
				if shared {
					v.AccessMode = types.AccessModeRWX
				}
			})
			f.svc.Volumes = []types.VolumeMount{{Name: "data", FSMode: "0200"}}
			f.lock(".", 0o755)
			require.NoError(t, start())
			require.Equal(t, []string{"initdb"}, calls(), "a new one")
			require.Equal(t, os.FileMode(0o200), f.mode())

			f.lock(".", 0o755)
			f.write("pg/PG_VERSION")
			f.change(func(v *types.Volume) { v.InitializedFor = nil })
			f.lock(".", 0o200)
			if err := start(); shared {
				require.ErrorContains(t, err, "can't tell") // others may be using it, so runed doesn't open it
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, calls())
			assert.Equal(t, os.FileMode(0o200), f.mode())
		})
	}
}

// What can't be read for another reason isn't missing either.
func TestFileMissing_AnotherError(t *testing.T) {
	f, start, calls := newFileMissing(t)
	require.NoError(t, os.Symlink("pg", filepath.Join(f.dir, "pg")))
	require.ErrorContains(t, start(), "can't tell whether /data/pg/PG_VERSION exists")
	assert.Empty(t, calls())
}

func TestFileMissing_BelowAFile(t *testing.T) {
	f, start, calls := newFileMissing(t)
	f.write("pg")
	require.NoError(t, start())
	assert.Equal(t, []string{"initdb"}, calls())
}

// Nobody knows about the closed one, but the file is in the other.
func TestFileMissing_InOneOfTwoVolumes(t *testing.T) {
	f, start, calls := newFileMissing(t)
	other := t.TempDir()
	f.addVolume("other", other)
	f.inst.Metadata.VolumeMounts[1].MountPath = "/data"
	f.write("pg/x")
	f.lock("pg", 0)
	require.ErrorContains(t, start(), "can't tell")
	require.NoError(t, os.MkdirAll(filepath.Join(other, "pg"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(other, "pg", "PG_VERSION"), nil, 0o600))
	require.NoError(t, start())
	assert.Empty(t, calls())
}

// An earlier step can close the directory in the same start.
func TestFileMissing_AfterAnotherStep(t *testing.T) {
	step := func(name string, runIf types.RunIf) types.InitStep {
		return types.InitStep{Name: name, Image: "x", Command: "x", RestartPolicy: types.InitStepRestartNever, RunIf: runIf}
	}
	t.Run("that made it", func(t *testing.T) {
		_, start, calls := newFileMissing(t, step("mkdir", types.RunIf{Type: types.RunIfAlways}), initdb)
		require.NoError(t, start())
		assert.Equal(t, []string{"mkdir", "initdb"}, calls(), "a new service must start")
		require.NoError(t, start())
		assert.Equal(t, []string{"mkdir"}, calls())
	})
	t.Run("for the same file", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("restore", initdb.RunIf), initdb)
		for range 2 {
			require.ErrorContains(t, start(), `Init step "restore" looks for the same file and has finished`)
		}
		assert.Equal(t, []string{"restore"}, calls(), "initdb could erase what it restored")
		f.lock("pg", 0o750)
		require.NoError(t, start())
		assert.Empty(t, calls())
	})
	t.Run("for the same file, which it didn't make", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("mkdir", initdb.RunIf), initdb)
		require.ErrorContains(t, start(), "use runIf always for it")
		f.svc.InitSteps[0].RunIf = types.RunIf{Type: types.RunIfAlways}
		f.lock("pg", 0o750)
		require.NoError(t, start())
		assert.Equal(t, []string{"mkdir", "mkdir", "initdb"}, calls())
	})
	t.Run("for the same file, in the first of two volumes", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("restore", initdb.RunIf), initdb)
		other := t.TempDir()
		f.addVolume("other", other)
		f.inst.Metadata.VolumeMounts[1].MountPath = "/data"
		require.ErrorContains(t, start(), "has finished")
		require.NoError(t, os.Mkdir(filepath.Join(other, "pg"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(other, "pg", "PG_VERSION"), nil, 0o600))
		require.NoError(t, start())
		assert.Equal(t, []string{"restore"}, calls())
	})
	t.Run("that closed it over the file", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("mkdir", types.RunIf{Type: types.RunIfAlways}), initdb)
		f.write("pg/PG_VERSION")
		require.NoError(t, start())
		assert.Equal(t, []string{"mkdir"}, calls())
	})
	t.Run("and before one that fails", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("restore", initdb.RunIf), step("fails", types.RunIf{Type: types.RunIfAlways}))
		require.Error(t, start())
		require.Error(t, start())
		assert.Equal(t, []string{"restore", "fails", "fails"}, calls(), "finished steps don't run again")
		f.svc.InitSteps = f.svc.InitSteps[:1]
		require.NoError(t, start())
		for key := range f.volume().InitializedFor {
			assert.NotContains(t, key, " by ")
		}
	})
	t.Run("that was the same one before a correction", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("mkdir", initdb.RunIf), step("fails", types.RunIf{Type: types.RunIfAlways}))
		require.Error(t, start())
		f.svc.InitSteps = []types.InitStep{step("mkdir", initdb.RunIf)}
		f.svc.InitSteps[0].Command = "corrected"
		require.ErrorContains(t, start(), `Init step "mkdir" looks for the same file and has finished`, "it may still have to make the file")
		assert.Equal(t, []string{"mkdir", "fails"}, calls())
	})
	t.Run("that was renamed after the service started", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("restore", initdb.RunIf))
		require.NoError(t, start())
		f.svc.InitSteps = []types.InitStep{initdb}
		require.NoError(t, start())
		assert.Equal(t, []string{"restore"}, calls())
	})
	t.Run("once the volume was emptied", func(t *testing.T) {
		f, start, calls := newFileMissing(t, step("mkdir", types.RunIf{Type: types.RunIfAlways}), initdb)
		require.NoError(t, start())
		calls()
		f.lock("pg", 0o700)
		require.NoError(t, os.RemoveAll(filepath.Join(f.dir, "pg")))
		require.NoError(t, start())
		assert.Equal(t, []string{"mkdir", "initdb"}, calls())
	})
}

// The link works in the container, so the file can be there.
func TestFileMissing_BehindALink(t *testing.T) {
	for name, tc := range map[string]struct {
		links   map[string]string
		subPath string
		runs    bool
		err     string
	}{
		"absolute":           {links: map[string]string{"pg": "/data/pg16"}, err: "pg to /data/pg16"},
		"to an absolute one": {links: map[string]string{"pg": "cur", "cur": "/data/pg16"}, err: "cur to /data/pg16"},
		"to another mount":   {links: map[string]string{"pg": "../pgdata"}, err: "pg to ../pgdata"},
		"relative":           {links: map[string]string{"pg": "cur", "cur": "pg16"}},
		"to nothing yet":     {links: map[string]string{"pg": "pg17"}, runs: true},
		"in the subPath, which the runner follows": {links: map[string]string{"sub": "DIR/real"}, subPath: "sub", runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, start, calls := newFileMissing(t)
			f.write("pg16/PG_VERSION")
			f.write("real/other")
			for from, to := range tc.links {
				require.NoError(t, os.Symlink(strings.Replace(to, "DIR", f.dir, 1), filepath.Join(f.dir, from)))
			}
			f.inst.Metadata.VolumeMounts[0].SubPath = tc.subPath
			if err := start(); tc.err != "" {
				require.ErrorContains(t, err, "can't follow the symbolic link "+filepath.Join(f.dir, tc.err))
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.runs, len(calls()) == 1)
		})
	}
}

// The service that writes to it may be running.
func TestFileMissing_LeavesAReadOnlyMountClosed(t *testing.T) {
	f, start, calls := newFileMissing(t)
	f.inst.Metadata.VolumeMounts[0].ReadOnly = true
	f.lock(".", 0o200)
	require.ErrorContains(t, start(), "isn't allowed to read "+f.dir+". ")
	assert.Empty(t, calls())
}

func TestFileMissing_InOneOfTwoClosedVolumes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read a directory that is closed to others")
	}
	for _, known := range []string{"data", "other"} {
		t.Run(known, func(t *testing.T) {
			f, start, calls := newFileMissing(t)
			other := t.TempDir()
			f.addVolume("other", other)
			f.inst.Metadata.VolumeMounts[1].MountPath = "/data"
			for _, dir := range []string{f.dir, other} {
				require.NoError(t, os.Mkdir(filepath.Join(dir, "pg"), 0))
				t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "pg"), 0o700) })
			}
			require.ErrorContains(t, start(), "can't tell")
			require.ErrorContains(t, start(), "Don't go back to an older version of runed")
			var v types.Volume
			require.NoError(t, f.ts.Get(context.Background(), types.ResourceTypeVolume, "default", known, &v))
			v.InitializedFor = map[string]time.Time{volumeKey(f.svc): time.Now()}
			require.NoError(t, f.ts.Update(context.Background(), types.ResourceTypeVolume, "default", known, &v))
			require.NoError(t, start())
			assert.Empty(t, calls())
		})
	}
}

// runed leaves a shared volume closed, but looks before fsMode closes it.
func TestFileMissing_NamesWhatWasClosedBefore(t *testing.T) {
	f, start, _ := newFileMissing(t)
	f.change(func(v *types.Volume) { v.AccessMode = types.AccessModeRWX })
	f.svc.Volumes = []types.VolumeMount{{Name: "data", FSMode: "0200"}}
	f.write("pg/PG_VERSION")
	f.lock("pg", 0)
	f.lock(".", 0o700)
	require.ErrorContains(t, start(), "isn't allowed to read "+filepath.Join(f.dir, "pg")+". ")
	require.ErrorContains(t, start(), "isn't allowed to read "+f.dir+". ")
}

// Without the record, a later start would wait for somebody to open the
// directory.
func TestFileMissing_TheServiceWaitsForTheRecord(t *testing.T) {
	for name, there := range map[string]bool{"of a file that is there": true, "of a step that ran": false} {
		t.Run(name, func(t *testing.T) {
			ctx, ts, tr, c := setupTestController(t)
			f := newFreshVolume(t, ts, initdb)
			if there {
				f.write("pg/PG_VERSION")
			}
			broken := &brokenVolumes{Store: ts, now: there}
			c.store = broken
			tr.InitFunc = func(int, types.InitStep) (int, error) { broken.now = true; return 0, nil }
			require.ErrorContains(t, c.runInitSteps(ctx, tr, f.svc, f.inst), "record initialization on volume default/data")
			assert.Equal(t, types.InstanceStatusFailed, f.inst.Status)
		})
	}
}
