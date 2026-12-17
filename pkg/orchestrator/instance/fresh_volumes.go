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
	c        *Controller
	instance *types.Instance
	service  *types.Service
	mounts   []initMount
}

type initMount struct {
	types.ResolvedVolumeMount
	ns          string
	initialized bool
	used        string // why the volume isn't fresh, or ""
	shared      bool   // more than one container may write to it
	stepsDone   []string
}

func (m initMount) volume() string { return m.ns + "/" + m.VolumeName }

func onFreshVolume(step types.InitStep) bool {
	return step.RunIf.Type == "" || step.RunIf.Type == types.RunIfFreshVolume
}

// initializedKey is the key a service has in Volume.InitializedFor.
func initializedKey(svc *types.Service) string { return svc.Namespace + "/" + svc.ID }

// initializingKey is the key a service has in Volume.Initializing. It has no
// ID, so that a service cast again after a rollback goes on where it stopped.
func initializingKey(svc *types.Service) string { return svc.Namespace + "/" + svc.Name }

// beginInit looks at the volumes that freshVolume steps can write to before any
// step runs, and records which are empty: the first step's output must not make
// them look used to the next, or to a retry.
func (c *Controller) beginInit(ctx context.Context, service *types.Service, instance *types.Instance) (*freshVolumes, error) {
	f := &freshVolumes{c: c, instance: instance, service: service}
	if instance.Metadata == nil {
		return f, nil
	}
	for _, rm := range instance.Metadata.VolumeMounts {
		if rm.VolumeName == "" {
			continue // host-only mount, no Volume resource to consult
		}
		if !slices.ContainsFunc(service.InitSteps, func(s types.InitStep) bool {
			return onFreshVolume(s) && (s.Volumes == nil || slices.Contains(s.Volumes, rm.Name))
		}) {
			continue
		}
		m := initMount{ResolvedVolumeMount: rm, ns: initVolumeNamespace(instance, rm)}
		if err := f.look(ctx, &m); err != nil {
			return nil, err
		}
		f.mounts = append(f.mounts, m)
	}
	return f, nil
}

// look decides whether m is fresh, and records it if so.
func (f *freshVolumes) look(ctx context.Context, m *initMount) error {
	var vol types.Volume
	if err := f.c.store.Get(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol); err != nil {
		return fmt.Errorf("read volume %s: %w", m.volume(), err)
	}
	begun := vol.Initializing[initializingKey(f.service)]
	_, m.initialized = vol.InitializedFor[initializedKey(f.service)]
	m.stepsDone = begun.StepsDone
	m.shared = vol.AccessMode == types.AccessModeRWX || vol.AccessMode == types.AccessModeROX
	m.used = ""
	if m.initialized || m.ReadOnly {
		return nil
	}
	if m.Source == "" {
		return fmt.Errorf("volume %s has no path on this node", m.volume())
	}

	sub := path.Clean(m.SubPath)
	if len(begun.StepsDone) > 0 && emptied(*m, append(slices.Clone(begun.SubPaths), sub)) {
		// Somebody emptied it, or it was made anew: the steps' output is gone.
		m.stepsDone = nil
		if err := f.record(ctx, *m, func(v *types.VolumeInit) { v.StepsDone = nil }); err != nil {
			return err
		}
	}
	// A step that had the whole volume can have made the directory.
	if !slices.ContainsFunc(begun.SubPaths, func(p string) bool { return pathIn(sub, p) }) {
		holds, err := lookInside(*m, sub)
		if errors.Is(err, os.ErrPermission) {
			return f.unreadable(ctx, m, vol, sub)
		}
		if err != nil {
			return fmt.Errorf("check whether volume %s is empty: %w", m.volume(), err)
		}
		switch holds {
		case noDirectory:
			// Nothing can be mounted there. Not recorded, as the spec may name
			// the wrong directory.
			return nil
		case someData:
			m.used = "already holds data"
			return nil
		}
		if err := f.record(ctx, *m, func(v *types.VolumeInit) { v.SubPaths = append(v.SubPaths, sub) }); err != nil {
			return err
		}
	}
	if !m.shared {
		return nil
	}

	// Checked once it is recorded: a container that starts after that removes
	// the record itself.
	writer, err := f.writer(ctx, vol, sub)
	if err != nil || writer == "" {
		return err
	}
	m.used = "is in use by " + writer
	return f.record(ctx, *m, func(v *types.VolumeInit) {
		v.SubPaths = slices.DeleteFunc(v.SubPaths, func(p string) bool { return pathsOverlap(p, sub) })
	})
}

// unreadable stops the service: a step could erase data that runed can't see,
// and without the step the volume may never be initialized.
func (f *freshVolumes) unreadable(ctx context.Context, m *initMount, vol types.Volume, sub string) error {
	if m.shared {
		writer, err := f.writer(ctx, vol, sub)
		if err != nil {
			return err
		}
		if writer != "" {
			m.used = "is in use by " + writer
			return nil
		}
	}
	return fmt.Errorf("can't tell whether volume %s holds data that a freshVolume init step could erase: "+
		"runed isn't allowed to read %s. Make that directory readable to it for the next attempt, for example with chmod o+rx",
		m.volume(), filepath.Join(m.Source, sub))
}

// writer names an instance whose main container may write to sub on vol, if
// there is one. Those that haven't got that far go through beforeMain first.
func (f *freshVolumes) writer(ctx context.Context, vol types.Volume, sub string) (string, error) {
	var instances []types.Instance
	if err := f.c.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
		return "", fmt.Errorf("check which instances use volume %s/%s: %w", vol.Namespace, vol.Name, err)
	}
	for _, in := range types.VolumeUsers(vol, instances, f.instance.ID) {
		if in.Status == types.InstanceStatusPending || in.Status == types.InstanceStatusInitializing || in.Metadata == nil {
			continue
		}
		for _, m := range in.Metadata.VolumeMounts {
			if m.VolumeName == vol.Name && types.NS(initVolumeNamespace(&in, m)) == types.NS(vol.Namespace) &&
				!m.ReadOnly && pathsOverlap(path.Clean(m.SubPath), sub) {
				return in.Namespace + "/" + in.Name, nil
			}
		}
	}
	return "", nil
}

func (f *freshVolumes) record(ctx context.Context, m initMount, change func(*types.VolumeInit)) error {
	var vol types.Volume
	err := f.c.store.UpdateFunc(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol, func() error {
		begun := vol.Initializing[initializingKey(f.service)]
		begun.SubPaths, begun.StepsDone = slices.Clone(begun.SubPaths), slices.Clone(begun.StepsDone)
		change(&begun)
		vol.Initializing = maps.Clone(vol.Initializing)
		if vol.Initializing == nil {
			vol.Initializing = map[string]types.VolumeInit{}
		}
		vol.Initializing[initializingKey(f.service)] = begun
		return nil
	})
	if err != nil {
		return fmt.Errorf("record initialization on volume %s: %w", m.volume(), err)
	}
	return nil
}

// of returns the mounts that tell whether step ran: those it can write to. A
// read-only one can be shared with instances that still need the step, so it
// counts only if there is no other.
func (f *freshVolumes) of(step types.InitStep) []initMount {
	var all, writable []initMount
	for _, m := range f.mounts {
		if step.Volumes != nil && !slices.Contains(step.Volumes, m.Name) {
			continue
		}
		all = append(all, m)
		if !m.ReadOnly {
			writable = append(writable, m)
		}
	}
	if len(writable) > 0 {
		return writable
	}
	return all
}

// skip says why a freshVolume step must not run now, or "" if it should. It
// looks at shared volumes again, as another service can have started since. held
// means that the volume may not be initialized, so somebody should know.
func (f *freshVolumes) skip(ctx context.Context, step types.InitStep) (reason string, held bool, err error) {
	used := ""
	for _, m := range f.of(step) {
		if m.shared && m.used == "" {
			if err := f.look(ctx, &m); err != nil {
				return "", false, err
			}
		}
		if m.initialized {
			return fmt.Sprintf("freshVolume: %s already initialised for %s", m.volume(), initializedKey(f.service)), false, nil
		}
		if slices.Contains(m.stepsDone, step.Name) {
			return "freshVolume: it finished in an earlier attempt", false, nil
		}
		if m.used != "" {
			used = m.volume() + " " + m.used
		}
	}
	if used == "" {
		return "", false, nil
	}
	return fmt.Sprintf("volume %s, and the step could erase data there. To run it, empty the volume first", used), true, nil
}

// done records that step finished, so that a retry after a later step fails
// doesn't run it again: many refuse to run twice.
func (f *freshVolumes) done(ctx context.Context, step types.InitStep) error {
	if !onFreshVolume(step) {
		return nil
	}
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
func (f *freshVolumes) finish(ctx context.Context) error {
	return f.c.beforeMain(ctx, f.instance, f.service)
}

// beforeMain ends, on the volumes the main container can write to, every
// service's claim that only init steps have written there. The container must
// not start if that fails: a step could then run on its data later.
// initialized is the instance's service if its init steps have all finished.
func (c *Controller) beforeMain(ctx context.Context, instance *types.Instance, initialized *types.Service) error {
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
			done := ""
			if initialized != nil {
				done = initializingKey(initialized)
			}
			if len(vol.Initializing[done].StepsDone) > 0 {
				vol.InitializedFor = maps.Clone(vol.InitializedFor)
				if vol.InitializedFor == nil {
					vol.InitializedFor = map[string]time.Time{}
				}
				vol.InitializedFor[initializedKey(initialized)] = time.Now().UTC()
			}
			vol.Initializing = stillInitializing(vol.Initializing, done, m)
			return nil
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("record on volume %s/%s that the service starts: %w", ns, m.VolumeName, err)
		}
	}
	return nil
}

// stillInitializing is what remains of begun once a main container with mount
// m starts and the service done has finished.
func stillInitializing(begun map[string]types.VolumeInit, done string, m types.ResolvedVolumeMount) map[string]types.VolumeInit {
	left := map[string]types.VolumeInit{}
	for key, b := range begun {
		if key == done {
			continue
		}
		if !m.ReadOnly {
			b.SubPaths = slices.DeleteFunc(slices.Clone(b.SubPaths), func(p string) bool {
				return pathsOverlap(p, path.Clean(m.SubPath))
			})
		}
		if len(b.SubPaths) > 0 || len(b.StepsDone) > 0 {
			left[key] = b
		}
	}
	return left
}

func pathsOverlap(a, b string) bool { return pathIn(a, b) || pathIn(b, a) }

func pathIn(p, dir string) bool { return dir == "." || p == dir || strings.HasPrefix(p, dir+"/") }

func initVolumeNamespace(instance *types.Instance, m types.ResolvedVolumeMount) string {
	if m.VolumeNamespace != "" {
		return m.VolumeNamespace
	}
	return instance.Namespace
}
