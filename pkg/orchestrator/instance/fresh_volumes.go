package instance

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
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
	held     map[string]bool // volumes that a step should have run on and didn't
}

type initMount struct {
	types.ResolvedVolumeMount
	ns          string
	initialized bool
	used        string // why the volume isn't fresh, or ""
	shared      bool   // more than one container may write to it
	stepsDone   []string
	reported    []string
}

func sharedVolume(v types.Volume) bool {
	return v.AccessMode == types.AccessModeRWX || v.AccessMode == types.AccessModeROX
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

// initStepID tells a step from another of the same name, which a corrected cast
// can bring. It leaves out what only decides how the step is run.
func initStepID(step types.InitStep) (string, error) {
	step.RunIf, step.RestartPolicy, step.Timeout = types.RunIf{}, "", 0
	step.Resources, step.SecurityContext = nil, nil
	b, err := json.Marshal(step)
	if err != nil {
		return "", fmt.Errorf("identify init step %q: %w", step.Name, err)
	}
	return fmt.Sprintf("%s@%x", step.Name, sha256.Sum256(b))[:len(step.Name)+13], nil
}

// beginInit looks at the volumes that freshVolume steps can write to before any
// step runs, and records which are empty: the first step's output must not make
// them look used to the next, or to a retry.
func (c *Controller) beginInit(ctx context.Context, service *types.Service, instance *types.Instance) (*freshVolumes, error) {
	f := &freshVolumes{c: c, instance: instance, service: service, held: map[string]bool{}}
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
		resumed := func(o initMount) bool { return o.volume() == m.volume() && !o.ReadOnly }
		if !slices.ContainsFunc(f.mounts, resumed) {
			if err := f.resume(ctx, m); err != nil {
				return f, err
			}
		}
		f.mounts = append(f.mounts, m)
		if err := f.look(ctx, &f.mounts[len(f.mounts)-1]); err != nil {
			return f, err
		}
	}
	return f, nil
}

// resume goes on with the initialization that an earlier attempt left on m's
// volume. It fails if somebody else has written there since: the steps could
// erase that, and without them the volume is only half initialized.
func (f *freshVolumes) resume(ctx context.Context, m initMount) error {
	var vol types.Volume
	if err := f.c.store.Get(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol); err != nil {
		return fmt.Errorf("read volume %s: %w", m.volume(), err)
	}
	begun := vol.Initializing[initializingKey(f.service)]
	if m.ReadOnly || m.Source == "" || len(begun.SubPaths) == 0 {
		return nil
	}
	m.shared = sharedVolume(vol)
	changed, empty, err := f.compare(ctx, &m, vol, begun)
	if err != nil {
		return err
	}
	// If it was emptied, or made anew, the steps can start over.
	if changed && !empty && len(begun.Running) == 0 {
		return fmt.Errorf("volume %s was changed after its init steps stopped before the end, and they could erase what is there now. "+
			"To run them from the start, empty the volume. To keep what is there, remove the freshVolume steps from the service",
			m.volume())
	}
	return f.record(ctx, m, func(v *types.VolumeInit) {
		if changed && empty {
			v.StepsDone = nil
		}
	})
}

// compare tells whether m's volume holds something else than the steps left, and
// whether it is empty now.
func (f *freshVolumes) compare(ctx context.Context, m *initMount, vol types.Volume, begun types.VolumeInit) (changed, empty bool, err error) {
	empty = true
	for _, sub := range begun.SubPaths {
		was, known := begun.Left[sub]
		now, err := whatIsLeft(*m, sub)
		switch {
		case err == nil:
			changed = changed || (known && now != was)
			empty = empty && now == nothingLeft
			continue
		case !errors.Is(err, os.ErrPermission):
			return false, false, fmt.Errorf("check what volume %s holds: %w", m.volume(), err)
		case known && len(begun.Running) == 0: // it could be read when the steps stopped
			if err := f.unreadable(ctx, m, vol, sub); err != nil {
				return false, false, err
			}
		}
		empty = false
	}
	return changed, empty, nil
}

// stopped records what the steps have left on the volumes, for resume.
func (f *freshVolumes) stopped(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	for _, m := range f.mounts {
		if m.ReadOnly || m.initialized {
			continue
		}
		err := f.takeStock(ctx, m, func(v *types.VolumeInit) {
			v.Running = slices.DeleteFunc(v.Running, func(id string) bool { return id == f.instance.ID })
		})
		if err != nil {
			f.c.logger.Warn("Cannot record what init steps left on a volume; data that someone adds now will look like theirs",
				log.Str("volume", m.volume()), log.Err(err))
		}
	}
}

// takeStock records what m's volume holds now, along with change.
func (f *freshVolumes) takeStock(ctx context.Context, m initMount, change func(*types.VolumeInit)) error {
	var vol types.Volume
	if err := f.c.store.Get(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol); err != nil {
		return fmt.Errorf("record initialization on volume %s: %w", m.volume(), err)
	}
	m.shared = sharedVolume(vol)
	left := map[string]string{}
	for _, sub := range vol.Initializing[initializingKey(f.service)].SubPaths {
		now, err := whatIsLeft(m, sub)
		if err == nil {
			left[sub] = now
		} else if !errors.Is(err, os.ErrPermission) { // a step can have closed it
			return err
		}
	}
	return f.record(ctx, m, func(v *types.VolumeInit) {
		v.Left = left
		change(v)
	})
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
	m.reported = vol.InitReported[initializedKey(f.service)]
	m.shared = sharedVolume(vol)
	m.used = ""
	if m.initialized || m.ReadOnly {
		return nil
	}
	if m.Source == "" {
		return fmt.Errorf("volume %s has no path on this node", m.volume())
	}

	sub := path.Clean(m.SubPath)
	if !slices.ContainsFunc(begun.SubPaths, func(p string) bool { return pathIn(sub, p) }) {
		entries, err := lookInside(*m, sub)
		if errors.Is(err, os.ErrPermission) {
			return f.unreadable(ctx, m, vol, sub)
		}
		if err != nil {
			return fmt.Errorf("check whether volume %s is empty: %w", m.volume(), err)
		}
		if len(entries) > 0 {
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
	return f.record(ctx, *m, func(v *types.VolumeInit) { *v = without(*v, sub) })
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
		begun = without(begun)
		if !slices.Contains(begun.Running, f.instance.ID) {
			begun.Running = append(begun.Running, f.instance.ID)
		}
		change(&begun)
		vol.Initializing = maps.Clone(vol.Initializing)
		if vol.Initializing == nil {
			vol.Initializing = map[string]types.VolumeInit{}
		}
		vol.Initializing[initializingKey(f.service)] = begun
		if len(begun.SubPaths) == 0 && len(begun.StepsDone) == 0 {
			delete(vol.Initializing, initializingKey(f.service))
		}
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
// means that a volume may not be initialized, and news that nobody was told.
func (f *freshVolumes) skip(ctx context.Context, step types.InitStep) (reason string, held, news bool, err error) {
	id, err := initStepID(step)
	if err != nil {
		return "", false, false, err
	}
	var used, fresh, ready string
	var names []string
	for _, m := range f.of(step) {
		if m.shared && m.used == "" {
			if err := f.look(ctx, &m); err != nil {
				return "", false, false, err
			}
		}
		names = append(names, m.volume())
		switch {
		case m.initialized:
			ready, reason = m.volume(), fmt.Sprintf("freshVolume: %s already initialised for %s", m.volume(), initializedKey(f.service))
			continue
		case slices.Contains(m.stepsDone, id):
			ready, reason = m.volume(), "freshVolume: it finished in an earlier attempt"
			continue
		case m.used != "":
			used = m.volume()
			reason = fmt.Sprintf("volume %s %s, and the step could erase data there. To run it, empty ", used, m.used)
			news = news || !slices.Contains(m.reported, id)
		default:
			fresh, news = m.volume(), true
		}
	}
	switch {
	case used == "" && (fresh == "" || ready == ""):
		return reason, false, false, nil
	case ready != "":
		reason = fmt.Sprintf("volume %s isn't marked as initialized, but volume %s already is, and the step could erase data there. "+
			"To initialize only the first one, use a step that names it under volumes", cmp.Or(fresh, used), ready)
	case len(names) > 1:
		reason += "every volume it uses first: " + strings.Join(names, ", ")
	default:
		reason += "the volume first"
	}
	for _, name := range names {
		f.held[name] = true
	}
	return reason, true, news, nil
}

// done records that step finished, so that a retry after a later step fails
// doesn't run it again: many refuse to run twice.
func (f *freshVolumes) done(ctx context.Context, step types.InitStep) error {
	if !onFreshVolume(step) {
		return nil
	}
	id, err := initStepID(step)
	if err != nil {
		return err
	}
	for _, m := range f.of(step) {
		if m.initialized {
			continue
		}
		if err := f.takeStock(ctx, m, func(v *types.VolumeInit) {
			if !slices.Contains(v.StepsDone, id) {
				v.StepsDone = append(v.StepsDone, id)
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// finish marks the volumes that their steps ran on as initialized.
func (f *freshVolumes) finish(ctx context.Context) error {
	return f.c.beforeMain(ctx, f.instance, f)
}

// beforeMain ends, on the volumes the main container can write to, every
// service's claim that only init steps have written there. The container must
// not start if that fails: a step could then run on its data later.
// f is nil if the instance's service has no init steps.
func (c *Controller) beforeMain(ctx context.Context, instance *types.Instance, f *freshVolumes) error {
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
			done, changed := "", false
			if f != nil {
				done = initializingKey(f.service)
				changed = f.settle(&vol, ns+"/"+m.VolumeName)
			}
			if len(vol.Initializing) == 0 && !changed {
				return store.ErrSkipUpdate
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

// settle marks vol as initialized or, if a step was skipped that should have run
// on it, its steps as reported. It tells whether it changed vol.
func (f *freshVolumes) settle(vol *types.Volume, name string) bool {
	key := initializedKey(f.service)
	on := func(m initMount) bool { return m.volume() == name }
	if _, ok := vol.InitializedFor[key]; ok || !slices.ContainsFunc(f.mounts, on) {
		return false
	}
	if !f.held[name] {
		if len(vol.Initializing[initializingKey(f.service)].StepsDone) == 0 {
			return false
		}
		vol.InitializedFor = maps.Clone(vol.InitializedFor)
		if vol.InitializedFor == nil {
			vol.InitializedFor = map[string]time.Time{}
		}
		vol.InitializedFor[key] = time.Now().UTC()
		return true
	}
	var steps []string
	for _, step := range f.service.InitSteps {
		if id, err := initStepID(step); err == nil && onFreshVolume(step) && slices.ContainsFunc(f.of(step), on) {
			steps = append(steps, id)
		}
	}
	if slices.Equal(vol.InitReported[key], steps) {
		return false
	}
	vol.InitReported = maps.Clone(vol.InitReported)
	if vol.InitReported == nil {
		vol.InitReported = map[string][]string{}
	}
	vol.InitReported[key] = steps
	return true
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
			b = without(b, path.Clean(m.SubPath))
		}
		if len(b.SubPaths) > 0 {
			left[key] = b
		}
	}
	return left
}

// without returns a copy of v that claims nothing in subs.
func without(v types.VolumeInit, subs ...string) types.VolumeInit {
	v.SubPaths = slices.DeleteFunc(slices.Clone(v.SubPaths), func(p string) bool {
		return slices.ContainsFunc(subs, func(sub string) bool { return pathsOverlap(p, sub) })
	})
	v.StepsDone, v.Running = slices.Clone(v.StepsDone), slices.Clone(v.Running)
	return v
}

func pathsOverlap(a, b string) bool { return pathIn(a, b) || pathIn(b, a) }

func pathIn(p, dir string) bool { return dir == "." || p == dir || strings.HasPrefix(p, dir+"/") }

func initVolumeNamespace(instance *types.Instance, m types.ResolvedVolumeMount) string {
	if m.VolumeNamespace != "" {
		return m.VolumeNamespace
	}
	return instance.Namespace
}
