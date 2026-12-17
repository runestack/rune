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
	"time"

	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// freshVolumes decides which freshVolume init steps of one instance start run.
//
// Such a step may erase what its volumes hold. That a volume has no record of
// having been initialized proves nothing: it can be retained from a deleted
// service, restored from a snapshot, or used by another service. So the step
// runs only if each volume it can write to was empty when initialization began,
// and only init steps have written to it since. Volume.Initializing records
// that, and lasts until a main container that mounts the volume starts.
type freshVolumes struct {
	c          *Controller
	instance   *types.Instance
	serviceKey string
	mounts     []initMount
}

type initMount struct {
	types.ResolvedVolumeMount
	ns          string
	initialized bool
	fresh       bool
	stepsDone   []string
}

func (m initMount) volume() string { return m.ns + "/" + m.VolumeName }

func onFreshVolume(step types.InitStep) bool {
	return step.RunIf.Type == "" || step.RunIf.Type == types.RunIfFreshVolume
}

// initStepServiceKey is the key a service has in Volume.InitializedFor and
// Volume.Initializing.
func initStepServiceKey(svc *types.Service) string {
	return svc.Namespace + "/" + svc.ID
}

// beginInit looks at the instance's volumes before any step runs, and records
// which are empty: the first step's output must not make them look used to the
// next, or to a retry.
func (c *Controller) beginInit(ctx context.Context, service *types.Service, instance *types.Instance) (*freshVolumes, error) {
	f := &freshVolumes{c: c, instance: instance, serviceKey: initStepServiceKey(service)}
	if instance.Metadata == nil {
		return f, nil
	}
	for _, rm := range instance.Metadata.VolumeMounts {
		if rm.VolumeName == "" {
			continue // host-only mount, no Volume resource to consult
		}
		m := initMount{ResolvedVolumeMount: rm, ns: initVolumeNamespace(instance, rm)}
		var vol types.Volume
		if err := c.store.Get(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol); err != nil {
			return nil, fmt.Errorf("read volume %s: %w", m.volume(), err)
		}
		_, m.initialized = vol.InitializedFor[f.serviceKey]
		begun := vol.Initializing[f.serviceKey]
		m.stepsDone = begun.StepsDone
		m.fresh = slices.Contains(begun.SubPaths, path.Clean(m.SubPath))
		if !m.initialized && !m.fresh && !m.ReadOnly {
			if err := f.begin(ctx, &m, vol); err != nil {
				return nil, err
			}
		}
		f.mounts = append(f.mounts, m)
	}
	return f, nil
}

func (f *freshVolumes) begin(ctx context.Context, m *initMount, vol types.Volume) error {
	if m.Source == "" {
		return fmt.Errorf("volume %s has no path on this node", m.volume())
	}
	info, err := os.Stat(filepath.Join(m.Source, m.SubPath))
	if errors.Is(err, os.ErrNotExist) {
		// Nothing can be mounted there. Not recorded, as the spec may name
		// the wrong directory.
		m.fresh = true
		return nil
	}
	if err == nil && info.IsDir() {
		m.fresh, err = emptyDir(filepath.Join(m.Source, m.SubPath))
	}
	if err != nil {
		return fmt.Errorf("check whether volume %s is empty: %w", m.volume(), err)
	}
	if !m.fresh {
		return nil
	}
	if vol.AccessMode == types.AccessModeRWX {
		var instances []types.Instance
		if err := f.c.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
			return fmt.Errorf("check which instances use volume %s: %w", m.volume(), err)
		}
		if len(types.VolumeUsers(vol, instances, f.instance.ID)) > 0 {
			return nil // they can write to it at any time
		}
	}
	return f.record(ctx, *m, func(v *types.VolumeInit) {
		v.SubPaths = append(v.SubPaths, path.Clean(m.SubPath))
	})
}

func (f *freshVolumes) record(ctx context.Context, m initMount, change func(*types.VolumeInit)) error {
	var vol types.Volume
	err := f.c.store.UpdateFunc(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol, func() error {
		begun := vol.Initializing[f.serviceKey]
		begun.SubPaths, begun.StepsDone = slices.Clone(begun.SubPaths), slices.Clone(begun.StepsDone)
		change(&begun)
		vol.Initializing = maps.Clone(vol.Initializing)
		if vol.Initializing == nil {
			vol.Initializing = map[string]types.VolumeInit{}
		}
		vol.Initializing[f.serviceKey] = begun
		return nil
	})
	if err != nil {
		return fmt.Errorf("record initialization on volume %s: %w", m.volume(), err)
	}
	return nil
}

func (f *freshVolumes) of(step types.InitStep) []initMount {
	var out []initMount
	for _, m := range f.mounts {
		if step.Volumes == nil || slices.Contains(step.Volumes, m.Name) {
			out = append(out, m)
		}
	}
	return out
}

// skip says why a freshVolume step must not run, or "" if it should.
func (f *freshVolumes) skip(step types.InitStep) string {
	used := ""
	for _, m := range f.of(step) {
		if m.initialized {
			return fmt.Sprintf("freshVolume: %s already initialised for %s", m.volume(), f.serviceKey)
		}
		if slices.Contains(m.stepsDone, step.Name) {
			return "freshVolume: it finished in an earlier attempt"
		}
		if !m.fresh && !m.ReadOnly {
			used = m.volume()
		}
	}
	if used == "" {
		return ""
	}
	f.c.emit(types.EventLevelWarn, f.instance, "InitStepSkipped", fmt.Sprintf(
		"Init step %q didn't run: volume %s already holds data, which the step could erase. To run it, empty the volume first",
		step.Name, used))
	return fmt.Sprintf("freshVolume: %s already holds data", used)
}

// done records that step finished, so that a retry after a later step fails
// doesn't run it again: many refuse to run twice.
func (f *freshVolumes) done(ctx context.Context, step types.InitStep) error {
	for _, m := range f.of(step) {
		if m.initialized {
			continue
		}
		if err := f.record(ctx, m, func(v *types.VolumeInit) {
			if !slices.Contains(v.StepsDone, step.Name) {
				v.StepsDone = append(v.StepsDone, step.Name)
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// finish marks the volumes that steps ran on as initialized.
func (f *freshVolumes) finish(ctx context.Context, service *types.Service, instance *types.Instance) error {
	return f.c.beforeMain(ctx, instance, initStepServiceKey(service), func(vol *types.Volume) bool {
		return len(vol.Initializing[f.serviceKey].StepsDone) > 0
	})
}

// beforeMain ends, on the volumes the main container can write to, every
// service's claim that only init steps have written there. The container must
// not start if that fails: a step could then run on its data later.
func (c *Controller) beforeMain(ctx context.Context, instance *types.Instance, serviceKey string, initialized func(*types.Volume) bool) error {
	if instance.Metadata == nil {
		return nil
	}
	for _, m := range instance.Metadata.VolumeMounts {
		if m.VolumeName == "" {
			continue
		}
		ns := initVolumeNamespace(instance, m)
		var vol types.Volume
		err := c.store.UpdateFunc(ctx, types.ResourceTypeVolume, ns, m.VolumeName, &vol, func() error {
			if len(vol.Initializing) == 0 {
				return store.ErrSkipUpdate
			}
			if initialized != nil && initialized(&vol) {
				vol.InitializedFor = maps.Clone(vol.InitializedFor)
				if vol.InitializedFor == nil {
					vol.InitializedFor = map[string]time.Time{}
				}
				vol.InitializedFor[serviceKey] = time.Now().UTC()
			}
			left := map[string]types.VolumeInit{}
			for key, begun := range vol.Initializing {
				if !m.ReadOnly {
					begun.SubPaths = slices.DeleteFunc(slices.Clone(begun.SubPaths), func(p string) bool {
						return pathsOverlap(p, path.Clean(m.SubPath))
					})
				}
				if key != serviceKey && (len(begun.SubPaths) > 0 || len(begun.StepsDone) > 0) {
					left[key] = begun
				}
			}
			vol.Initializing = left
			return nil
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("record on volume %s/%s that the service starts: %w", ns, m.VolumeName, err)
		}
	}
	return nil
}

func pathsOverlap(a, b string) bool {
	in := func(p, dir string) bool { return dir == "." || p == dir || strings.HasPrefix(p, dir+"/") }
	return in(a, b) || in(b, a)
}

func initVolumeNamespace(instance *types.Instance, m types.ResolvedVolumeMount) string {
	if m.VolumeNamespace != "" {
		return m.VolumeNamespace
	}
	return instance.Namespace
}

// emptyDir reports whether dir has nothing in it. A new ext4 filesystem has
// lost+found, which doesn't count.
func emptyDir(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrPermission) {
		return false, nil // a database took it for itself
	}
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() != "lost+found" }), nil
}
