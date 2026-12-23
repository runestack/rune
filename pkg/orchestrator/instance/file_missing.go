package instance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// fileCheck is what is known about the file of a fileMissing step in one mount.
type fileCheck struct {
	types.ResolvedVolumeMount
	ns     string
	file   string // in the volume
	rel    string // in the mount
	exists bool
	err    error  // why that isn't known
	closed string // the directory that runed can't look into
}

// checkFile looks for step's file in each mount that can hold it.
func (c *Controller) checkFile(ctx context.Context, step types.InitStep, instance *types.Instance) []fileCheck {
	if step.RunIf.Type != types.RunIfFileMissing {
		return nil
	}
	var checks []fileCheck
	for _, m := range selectInitVolumes(instance, step, step.RunIf.Volume) {
		if m.Source == "" || m.MountPath == "" {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(m.MountPath), filepath.Clean(step.RunIf.Path))
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		k := fileCheck{ResolvedVolumeMount: m, ns: initVolumeNamespace(instance, m), file: path.Join(m.SubPath, rel), rel: rel}
		c.lookForFile(ctx, &k)
		checks = append(checks, k)
	}
	return checks
}

// lookForFile sets k.err if it can't tell, which must not count as missing: a
// database closes its directory to others, and the step could erase it.
func (c *Controller) lookForFile(ctx context.Context, k *fileCheck) {
	k.exists, k.err = statFile(filepath.Join(k.Source, k.SubPath), k.rel)
	if !errors.Is(k.err, os.ErrPermission) {
		return
	}
	var vol types.Volume
	if c.store.Get(ctx, types.ResourceTypeVolume, k.ns, k.VolumeName, &vol) != nil || isShared(&vol) || k.ReadOnly {
		k.closed = closedDir(k.Source, k.file) // others may be using it, so it stays closed
		return
	}
	if err := letIn(k.Source, func() {
		if k.exists, k.err = statFile(filepath.Join(k.Source, k.SubPath), k.rel); errors.Is(k.err, os.ErrPermission) {
			k.closed = closedDir(k.Source, k.file)
		}
	}); err != nil {
		k.exists, k.err, k.closed = false, err, k.Source
	}
}

func statFile(root, file string) (bool, error) {
	_, err := os.Stat(filepath.Join(root, file))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, leadsElsewhere(root, file)
	}
	return err == nil, err
}

// leadsElsewhere fails if a symbolic link on the way from root to file leads
// somewhere else in the container than here.
func leadsElsewhere(root, file string) error {
	dir, rest := root, strings.Split(file, "/")
	for links := 0; len(rest) > 0 && links < 40; {
		next := filepath.Join(dir, rest[0])
		rest = rest[1:]
		to, err := os.Readlink(next)
		if err != nil {
			dir = next
			continue
		}
		if filepath.IsAbs(to) || !pathIn(filepath.Join(dir, to), root) {
			return fmt.Errorf("runed can't follow the symbolic link %s to %s. Use a path without it in runIf", next, to)
		}
		rest = append(strings.Split(to, "/"), rest...)
		links++
	}
	return nil
}

// beforeInit looks for the files of fileMissing steps before this start changes
// anything: fsMode or an earlier step can close their directories.
func (c *Controller) beforeInit(ctx context.Context, service *types.Service, instance *types.Instance) ([][]fileCheck, error) {
	files := make([][]fileCheck, len(service.InitSteps))
	for i, step := range service.InitSteps {
		files[i] = c.checkFile(ctx, step, instance)
		for _, k := range files[i] {
			if k.err != nil || k.exists {
				continue
			}
			if err := c.forgetFile(ctx, service, k); err != nil {
				return nil, err
			}
		}
	}
	return files, nil
}

// skipFileMissing says why the fileMissing step must not run, or "" if it
// should. before is what beforeInit found.
func (c *Controller) skipFileMissing(ctx context.Context, service *types.Service, instance *types.Instance, step types.InitStep, before []fileCheck) (string, error) {
	id, err := initStepID(step)
	if err != nil {
		return "", err
	}
	var unknown []fileCheck
	older, hint := false, ""
	for i, k := range c.checkFile(ctx, step, instance) {
		var rec fileRecord
		if k.err != nil {
			if rec, err = c.fileRecorded(ctx, service, k, id); err != nil {
				return "", err
			}
		}
		switch {
		case k.exists || (k.err != nil && before[i].exists):
			return fmt.Sprintf("fileMissing: %s exists in volume %q", step.RunIf.Path, k.Name), c.recordFile(ctx, service, k, "")
		case rec.initialized:
			return initializedBefore(step, k), nil
		case rec.by != "":
			unknown = append(unknown, k)
			hint = fmt.Sprintf("Init step %q looks for the same file and has finished. If it doesn't make that file, use runIf always for it. ", rec.by)
		case k.err == nil || before[i].err == nil:
		default:
			// What was closed then is what to open for the next start.
			unknown, older = append(unknown, before[i]), older || rec.older
		}
	}
	if len(unknown) == 0 {
		return "", nil
	}
	if !older || hint != "" {
		return "", cannotLook(service, step, unknown[0], hint)
	}
	for _, k := range unknown {
		if err := c.recordFile(ctx, service, k, ""); err != nil {
			return "", err
		}
	}
	reason := initializedBefore(step, unknown[0])
	c.emit(types.EventLevelWarn, instance, "InitStepSkipped", fmt.Sprintf("Init step %q didn't run: %s", step.Name, reason))
	return reason, nil
}

func initializedBefore(step types.InitStep, k fileCheck) string {
	return fmt.Sprintf("fileMissing: runed can't look for %s in volume %s/%s, but the volume was initialized before", step.RunIf.Path, k.ns, k.VolumeName)
}

func cannotLook(service *types.Service, step types.InitStep, k fileCheck, hint string) error {
	why := k.err.Error()
	if k.closed != "" {
		why = letGroupRead(k.closed)
	}
	return fmt.Errorf("can't tell whether %s exists in volume %s/%s, and the step could erase data there if it does: %s. %s%s. "+
		"Don't go back to an older version of runed before that: it would run the step",
		step.RunIf.Path, k.ns, k.VolumeName, why, hint, afterwards(service))
}

// fileKey is the key a service has in Volume.InitializedFor once a file of a
// fileMissing step was there, or the service started after all its steps. The
// key with a step's ID tells that only that one has finished: another, or the
// same one corrected, can still have to make the file.
func fileKey(svc *types.Service, file, step string) string {
	key := volumeKey(svc) + "#" + file
	if step != "" {
		key += " by " + step
	}
	return key
}

// fileRecord is what earlier starts recorded about a file.
type fileRecord struct {
	initialized bool   // or the step itself has finished
	by          string // only this other step has finished, or another version of it
	older       bool   // only an older version recorded something, for any step
}

func (c *Controller) fileRecorded(ctx context.Context, service *types.Service, k fileCheck, step string) (fileRecord, error) {
	var vol types.Volume
	if err := c.store.Get(ctx, types.ResourceTypeVolume, k.ns, k.VolumeName, &vol); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fileRecord{}, nil
		}
		return fileRecord{}, fmt.Errorf("read volume %s/%s: %w", k.ns, k.VolumeName, err)
	}
	rec := fileRecord{older: onlyVolumeKey(&vol, service)}
	for key := range vol.InitializedFor {
		if key == fileKey(service, k.file, "") || key == fileKey(service, k.file, step) {
			return fileRecord{initialized: true}, nil
		}
		if by, ok := strings.CutPrefix(key, fileKey(service, k.file, "")+" by "); ok {
			rec.by, _, _ = strings.Cut(by, "@")
		}
	}
	return rec, nil
}

// fileStepDone records that step has finished, for a start after a later one
// fails.
func (c *Controller) fileStepDone(ctx context.Context, service *types.Service, step types.InitStep, files []fileCheck) error {
	id, err := initStepID(step)
	if err != nil {
		return err
	}
	for _, k := range files {
		if err := c.recordFile(ctx, service, k, id); err != nil {
			return err
		}
	}
	return nil
}

// filesInitialized ends the records of single steps once all have finished. A
// step that is changed or renamed later must not stop the service.
func (c *Controller) filesInitialized(ctx context.Context, service *types.Service, files [][]fileCheck) error {
	for _, k := range slices.Concat(files...) {
		if err := c.recordFile(ctx, service, k, ""); err != nil {
			return err
		}
	}
	return nil
}

// recordFile is for later starts that can't look for k's file. step is the one
// that has finished, or "" if the volume is initialized.
func (c *Controller) recordFile(ctx context.Context, service *types.Service, k fileCheck, step string) error {
	return c.updateFileRecords(ctx, service, k, func(keys map[string]time.Time) {
		if step == "" {
			deleteFileKeys(keys, service, k)
		}
		keys[fileKey(service, k.file, step)] = time.Now().UTC()
	}, fileKey(service, k.file, step))
}

// forgetFile is for a file that is certain to be missing.
func (c *Controller) forgetFile(ctx context.Context, service *types.Service, k fileCheck) error {
	return c.updateFileRecords(ctx, service, k, func(keys map[string]time.Time) { deleteFileKeys(keys, service, k) }, "")
}

func deleteFileKeys(keys map[string]time.Time, service *types.Service, k fileCheck) {
	maps.DeleteFunc(keys, func(key string, _ time.Time) bool {
		return key == fileKey(service, k.file, "") || strings.HasPrefix(key, fileKey(service, k.file, "")+" by ")
	})
}

// updateFileRecords applies change unless has is recorded or nothing changes.
func (c *Controller) updateFileRecords(ctx context.Context, service *types.Service, k fileCheck, change func(map[string]time.Time), has string) error {
	var vol types.Volume
	err := c.store.UpdateFunc(ctx, types.ResourceTypeVolume, k.ns, k.VolumeName, &vol, func() error {
		if _, ok := vol.InitializedFor[has]; ok {
			return store.ErrSkipUpdate
		}
		keys := maps.Clone(vol.InitializedFor)
		if keys == nil {
			keys = map[string]time.Time{}
		}
		if change(keys); maps.Equal(keys, vol.InitializedFor) {
			return store.ErrSkipUpdate
		}
		vol.InitializedFor = keys
		return nil
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("record initialization on volume %s/%s: %w", k.ns, k.VolumeName, err)
	}
	return nil
}
