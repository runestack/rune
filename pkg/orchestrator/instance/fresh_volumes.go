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
	"os/user"
	"path"
	"path/filepath"
	"slices"
	"strconv"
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
// runs only if each directory it can write to was empty when initialization
// began, and only init steps have written there since. Volume.Initializing
// records that, and lasts until a main container that mounts it starts.
type freshVolumes struct {
	c        *Controller
	instance *types.Instance
	service  *types.Service
	mounts   []*initMount
	before   map[string]types.VolumeInit // by volume, the record before this start
}

type initMount struct {
	types.ResolvedVolumeMount
	ns          string
	shared      bool // more than one container may write to the volume
	initialized bool
	used        string   // why the steps must not run here, or ""
	unread      bool     // used because runed can't read it
	stepsDone   []string // in earlier attempts
	reported    []string
	empty       bool // when this start began
	held        bool // a step should have run here and didn't
	recorded    bool
}

func (m *initMount) volume() string { return m.ns + "/" + m.VolumeName }

// sub is the directory of the volume that is mounted, or ".".
func (m *initMount) sub() string { return path.Clean(m.SubPath) }

// place names what is mounted, for messages.
func (m *initMount) place() string {
	if m.sub() == "." {
		return "volume " + m.volume()
	}
	return "directory " + m.sub() + " of volume " + m.volume()
}

// uses tells whether step is a freshVolume step that mounts m.
func (m *initMount) uses(step types.InitStep) bool {
	return onFreshVolume(step) && (step.Volumes == nil || slices.Contains(step.Volumes, m.Name))
}

func onFreshVolume(step types.InitStep) bool {
	return step.RunIf.Type == "" || step.RunIf.Type == types.RunIfFreshVolume
}

// initializedKey is the key a service has in Volume.InitializedFor for the
// directory sub, and volumeKey the one that older versions wrote for any.
func initializedKey(svc *types.Service, sub string) string { return volumeKey(svc) + ":" + sub }
func volumeKey(svc *types.Service) string                  { return svc.Namespace + "/" + svc.ID }

// onlyVolumeKey tells whether an older version recorded svc on vol, so that
// nobody knows which directory was meant.
func onlyVolumeKey(vol *types.Volume, svc *types.Service) bool {
	for key := range vol.InitializedFor {
		if strings.HasPrefix(key, initializedKey(svc, "")) {
			return false
		}
	}
	return !vol.InitializedFor[volumeKey(svc)].IsZero()
}

// keepFromOlder stops older versions from running the service's steps on vol:
// they look only for the key, and would erase data that this version left
// alone. The zero time tells this version that nothing was initialized.
func keepFromOlder(vol *types.Volume, svc *types.Service) (changed bool) {
	if _, ok := vol.InitializedFor[volumeKey(svc)]; ok {
		return false
	}
	setInitializedFor(vol, time.Time{}, volumeKey(svc))
	return true
}

func setInitializedFor(vol *types.Volume, at time.Time, keys ...string) {
	vol.InitializedFor = maps.Clone(vol.InitializedFor)
	if vol.InitializedFor == nil {
		vol.InitializedFor = map[string]time.Time{}
	}
	for _, key := range keys {
		vol.InitializedFor[key] = at
	}
}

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

// beginInit looks at what freshVolume steps can write to before any step runs,
// and records what is empty: the first step's output must not make it look used
// to the next, or to a retry.
func (c *Controller) beginInit(ctx context.Context, service *types.Service, instance *types.Instance) (*freshVolumes, error) {
	f := &freshVolumes{c: c, instance: instance, service: service, before: map[string]types.VolumeInit{}}
	if instance.Metadata == nil {
		return f, nil
	}
	for _, rm := range instance.Metadata.VolumeMounts {
		if rm.VolumeName == "" {
			continue // host-only mount, no Volume resource to consult
		}
		m := &initMount{ResolvedVolumeMount: rm, ns: initVolumeNamespace(instance, rm)}
		if !slices.ContainsFunc(service.InitSteps, m.uses) {
			continue
		}
		f.mounts = append(f.mounts, m)
	}
	for _, m := range f.mounts {
		if err := f.begin(ctx, m); err != nil {
			f.protect(ctx)
			return f, err
		}
	}
	return f, nil
}

// protect keeps older versions from running the steps after this one refused to
// start: people go back when a service doesn't. It covers each directory that
// may hold data that the steps didn't leave, as begin didn't get to all.
func (f *freshVolumes) protect(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	for _, m := range f.mounts {
		if m.initialized || m.recorded || m.ReadOnly || m.Source == "" {
			continue
		}
		if err := f.protectDir(ctx, m); err != nil {
			f.c.logger.Warn("Cannot keep an older version of runed from running init steps on a volume that may hold data",
				log.Str("volume", m.place()), log.Err(err))
		}
	}
}

func (f *freshVolumes) protectDir(ctx context.Context, m *initMount) error {
	var vol types.Volume
	if err := f.c.store.Get(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol); err != nil {
		return err
	}
	m.shared = isShared(&vol)
	now, err := whatIsLeft(m)
	dir, begun := vol.Initializing[initializingKey(f.service)].Dirs[m.sub()]
	if err == nil && (now == nothingLeft || (begun && !dir.Used && now == dir.Left)) {
		return nil
	}
	return f.update(ctx, m, func(vol *types.Volume, _ *types.VolumeInit) { keepFromOlder(vol, f.service) })
}

// begin decides whether steps may run on m, and records it. It fails if the
// directory is half initialized and somebody else has written there: the steps
// could erase that, and the service must not start without them.
func (f *freshVolumes) begin(ctx context.Context, m *initMount) error {
	var vol types.Volume
	if err := f.c.store.Get(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol); err != nil {
		return fmt.Errorf("read volume %s: %w", m.volume(), err)
	}
	m.shared = isShared(&vol)
	before, err := f.recordBefore(ctx, m, &vol)
	if err != nil {
		return err
	}
	dir := before.Dirs[m.sub()]
	older := onlyVolumeKey(&vol, f.service)
	_, m.initialized = vol.InitializedFor[initializedKey(f.service, m.sub())]
	m.reported = vol.InitReported[initializedKey(f.service, m.sub())]
	if m.ReadOnly || m.sub() == "." {
		m.initialized = m.initialized || older
	}
	if m.ReadOnly {
		m.stepsDone = dir.StepsDone
	}
	if m.initialized || m.ReadOnly {
		return nil
	}
	if m.Source == "" {
		return fmt.Errorf("volume %s has no path on this node", m.volume())
	}

	now, err := whatIsLeft(m)
	closed := errors.Is(err, os.ErrPermission)
	if err != nil && !closed {
		return fmt.Errorf("check what volume %s holds: %w", m.volume(), err)
	}
	if _, begun := before.Dirs[m.sub()]; begun && !dir.Used {
		dir, err = f.resume(ctx, m, dir, now, closed)
	} else {
		dir, err = f.firstLook(ctx, m, now, closed, older)
	}
	if err != nil || m.initialized {
		return err
	}
	if m.used != "" {
		dir = types.DirInit{Used: true}
	}
	if err := f.recordBegin(ctx, m, dir); err != nil {
		return err
	}
	m.stepsDone, m.empty, m.recorded = dir.StepsDone, !closed && now == nothingLeft, true
	// Checked once it is recorded: a container that starts after that removes
	// the record itself.
	return f.checkWriter(ctx, m)
}

// recordBefore returns the service's record on m's volume, vol, as it was
// before this start.
func (f *freshVolumes) recordBefore(ctx context.Context, m *initMount, vol *types.Volume) (types.VolumeInit, error) {
	if _, ok := f.before[m.volume()]; !ok {
		f.before[m.volume()] = vol.Initializing[initializingKey(f.service)]
		if err := f.endKilled(ctx, m); err != nil {
			return types.VolumeInit{}, err
		}
	}
	return f.before[m.volume()], nil
}

// endKilled records what steps left in the directories of m's volume that this
// start doesn't use, if runed was killed while they ran. Otherwise all that is
// put there until the service comes back to them would look like theirs.
func (f *freshVolumes) endKilled(ctx context.Context, m *initMount) error {
	if m.Source == "" {
		return nil
	}
	before := f.before[m.volume()]
	ended := map[string]types.DirInit{}
	for sub, dir := range before.Dirs {
		used := slices.ContainsFunc(f.mounts, func(o *initMount) bool {
			return o.volume() == m.volume() && o.sub() == sub && !o.ReadOnly
		})
		if used || dir.Used || len(dir.Running) == 0 {
			continue
		}
		running, err := f.stillRunning(ctx, dir.Running)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(running, func(id string) bool { return id != f.instance.ID }) {
			continue
		}
		there := *m
		there.SubPath = sub
		now, err := whatIsLeft(&there)
		if errors.Is(err, os.ErrPermission) {
			now = ""
		} else if err != nil { // no reason to stop a service that doesn't use it
			f.c.logger.Warn("Cannot record what init steps left on a volume; data that someone adds now will look like theirs",
				log.Str("volume", there.place()), log.Err(err))
			continue
		}
		dir.Left, dir.Running = now, nil
		ended[sub] = dir
	}
	if len(ended) == 0 {
		return nil
	}
	return f.update(ctx, m, func(_ *types.Volume, init *types.VolumeInit) {
		for sub, dir := range ended {
			if slices.Equal(init.Dirs[sub].Running, before.Dirs[sub].Running) {
				init.Dirs[sub] = dir
			}
		}
		f.before[m.volume()] = cloneInit(*init)
	})
}

// resume goes on with the initialization that an earlier attempt left in m. If
// runed was killed while a step ran, what it finds can be that step's.
func (f *freshVolumes) resume(ctx context.Context, m *initMount, dir types.DirInit, now string, closed bool) (types.DirInit, error) {
	killed := len(dir.Running) > 0
	switch {
	case closed && (killed || dir.Left == ""): // a step can have closed it
	case closed:
		return dir, f.unreadable(ctx, m)
	case now == nothingLeft && dir.Left != nothingLeft:
		dir.StepsDone = nil // somebody emptied it, or it was made anew
	case now == dir.Left || dir.Left == "" || killed:
	default:
		return dir, f.halfInitialized(m, "was changed after its init steps stopped before the end")
	}
	return dir, nil
}

// firstLook decides about a directory that the service has no claim on. older
// means that an older version recorded the service on some part of the volume.
func (f *freshVolumes) firstLook(ctx context.Context, m *initMount, now string, closed, older bool) (types.DirInit, error) {
	dirs := f.before[m.volume()].Dirs
	known, around := len(m.reported) > 0, false
	for sub, dir := range dirs {
		if dir.Used || sub == m.sub() || !pathsOverlap(sub, m.sub()) {
			continue
		}
		m.reported = nil // it was about what m held before that
		around = around || dir.Left != nothingLeft || len(dir.Running) > 0
	}
	around = around && !dirs[m.sub()].Used
	switch {
	case !closed && now == nothingLeft:
		return types.DirInit{Left: nothingLeft}, nil
	case older:
		m.initialized = true
		return types.DirInit{}, nil
	case closed && known && !around:
		m.used, m.unread = "can't be read by runed, so it may hold data", true // the service has run here, and can have closed it
		return types.DirInit{}, nil
	case closed:
		return types.DirInit{}, f.unreadable(ctx, m)
	case around:
		return types.DirInit{}, f.halfInitialized(m, "holds what init steps left before the end")
	}
	m.used = "already holds data"
	return types.DirInit{}, nil
}

// recordBegin records that steps may write to m from now on, unless dir is used.
func (f *freshVolumes) recordBegin(ctx context.Context, m *initMount, dir types.DirInit) error {
	before := f.before[m.volume()].Dirs[m.sub()].Running
	running, err := f.stillRunning(ctx, before)
	if err != nil {
		return err
	}
	return f.update(ctx, m, func(vol *types.Volume, init *types.VolumeInit) {
		if dir.Used {
			keepFromOlder(vol, f.service)
		}
		// Another instance can have begun since.
		dir.Running = slices.DeleteFunc(slices.Clone(init.Dirs[m.sub()].Running), func(id string) bool {
			return id == f.instance.ID || (slices.Contains(before, id) && !slices.Contains(running, id))
		})
		dir.Running = append(dir.Running, f.instance.ID)
		init.Dirs[m.sub()] = dir
	})
}

// stillRunning returns the instances among ids that init steps may be running
// for. The others are left over from when runed was killed.
func (f *freshVolumes) stillRunning(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var instances []types.Instance
	if err := f.c.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
		return nil, fmt.Errorf("check which init steps are running: %w", err)
	}
	var running []string
	for _, in := range instances {
		if slices.Contains(ids, in.ID) && in.Status == types.InstanceStatusInitializing {
			running = append(running, in.ID)
		}
	}
	return running, nil
}

// halfInitialized stops the service on a directory that its steps can neither
// go on with nor do without.
func (f *freshVolumes) halfInitialized(m *initMount, why string) error {
	return fmt.Errorf("%s %s, and they could erase what is there now. "+
		"To run them from the start, empty %s. To keep what is there, remove the freshVolume steps from the service. %s",
		m.place(), why, filepath.Join(m.Source, m.sub()), f.afterwards())
}

// unreadable stops the service: a step could erase data that runed can't see,
// and without the step the directory may never be initialized.
func (f *freshVolumes) unreadable(ctx context.Context, m *initMount) error {
	if m.shared {
		writer, err := f.writer(ctx, m)
		if err != nil {
			return err
		}
		if writer != "" {
			m.used = "is in use by " + writer
			return nil
		}
	}
	return fmt.Errorf("can't tell whether %s holds data that a freshVolume init step could erase: %s. %s",
		m.place(), letGroupRead(m.closed()), f.afterwards())
}

// closed returns the directory that keeps runed from looking inside m. The
// volume's own counts only if runed can't let itself in: fsMode closes it again
// at each start.
func (m *initMount) closed() string {
	dir := closedDir(m.Source, m.sub())
	if !m.shared && dir == m.Source {
		if err := letIn(m.Source, func() { dir = closedDir(m.Source, m.sub()) }); err != nil {
			return m.Source
		}
	}
	return dir
}

// letGroupRead says how to open dir to runed. Only to its group: Postgres won't
// start if everybody can read its directory.
func letGroupRead(dir string) string {
	group := runedGroup()
	return fmt.Sprintf("runed isn't allowed to read %s. Let its group read it for the next attempt: chgrp %s %s && chmod g+rx %s",
		dir, group, dir, dir)
}

func runedGroup() string {
	gid := strconv.Itoa(os.Getegid())
	if g, err := user.LookupGroupId(gid); err == nil {
		return g.Name
	}
	return gid
}

func (f *freshVolumes) afterwards() string { return afterwards(f.service) }

func afterwards(service *types.Service) string {
	return fmt.Sprintf("If it is Stalled by then, run: rune restart %s -n %s", service.Name, service.Namespace)
}

func isShared(vol *types.Volume) bool {
	return vol.AccessMode == types.AccessModeRWX || vol.AccessMode == types.AccessModeROX
}

// closedDir returns the directory on the way from root to sub that runed can't
// get past.
func closedDir(root, sub string) string {
	dir := root
	for _, name := range strings.Split(sub, "/") {
		if _, err := os.Stat(filepath.Join(dir, name)); errors.Is(err, os.ErrPermission) {
			return dir
		}
		dir = filepath.Join(dir, name)
	}
	return dir
}

// checkWriter holds the steps if a main container may write to m, which has to
// be asked again before each step: it can start at any time.
func (f *freshVolumes) checkWriter(ctx context.Context, m *initMount) error {
	if !m.shared || m.used != "" || m.initialized || m.ReadOnly {
		return nil
	}
	writer, err := f.writer(ctx, m)
	if err != nil || writer == "" {
		return err
	}
	m.used = "is in use by " + writer
	return f.update(ctx, m, func(vol *types.Volume, init *types.VolumeInit) {
		keepFromOlder(vol, f.service)
		init.Dirs[m.sub()] = types.DirInit{Used: true}
	})
}

// writer names an instance whose main container may write to m, if there is
// one. Those that haven't got that far go through beforeMain first.
func (f *freshVolumes) writer(ctx context.Context, m *initMount) (string, error) {
	var vol types.Volume
	if err := f.c.store.Get(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol); err != nil {
		return "", fmt.Errorf("read volume %s: %w", m.volume(), err)
	}
	var instances []types.Instance
	if err := f.c.store.ListAll(ctx, types.ResourceTypeInstance, &instances); err != nil {
		return "", fmt.Errorf("check which instances use volume %s: %w", m.volume(), err)
	}
	for _, in := range types.VolumeUsers(vol, instances, f.instance.ID) {
		if in.Status == types.InstanceStatusPending || in.Status == types.InstanceStatusInitializing || in.Metadata == nil {
			continue
		}
		for _, o := range in.Metadata.VolumeMounts {
			if o.VolumeName == vol.Name && types.NS(initVolumeNamespace(&in, o)) == types.NS(vol.Namespace) &&
				!o.ReadOnly && pathsOverlap(path.Clean(o.SubPath), m.sub()) {
				return in.Namespace + "/" + in.Name, nil
			}
		}
	}
	return "", nil
}

// update changes m's volume, and the service's record there in init.
func (f *freshVolumes) update(ctx context.Context, m *initMount, change func(vol *types.Volume, init *types.VolumeInit)) error {
	var vol types.Volume
	err := f.c.store.UpdateFunc(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol, func() error {
		key := initializingKey(f.service)
		init := cloneInit(vol.Initializing[key])
		change(&vol, &init)
		vol.Initializing = maps.Clone(vol.Initializing)
		if vol.Initializing == nil {
			vol.Initializing = map[string]types.VolumeInit{}
		}
		if vol.Initializing[key] = init; len(init.Dirs) == 0 {
			delete(vol.Initializing, key)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("record initialization on volume %s: %w", m.volume(), err)
	}
	return nil
}

func cloneInit(init types.VolumeInit) types.VolumeInit {
	if init.Dirs = maps.Clone(init.Dirs); init.Dirs == nil {
		init.Dirs = map[string]types.DirInit{}
	}
	return init
}

// stopped records what the steps have left, for resume.
func (f *freshVolumes) stopped(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	for _, m := range f.mounts {
		if !m.recorded {
			continue
		}
		err := f.takeStock(ctx, m, func(dir *types.DirInit) {
			dir.Running = slices.DeleteFunc(slices.Clone(dir.Running), func(id string) bool { return id == f.instance.ID })
		})
		if err != nil {
			f.c.logger.Warn("Cannot record what init steps left on a volume; data that someone adds now will look like theirs",
				log.Str("volume", m.volume()), log.Err(err))
		}
	}
}

// takeStock records what m holds now, along with change.
func (f *freshVolumes) takeStock(ctx context.Context, m *initMount, change func(*types.DirInit)) error {
	now, err := whatIsLeft(m)
	if errors.Is(err, os.ErrPermission) {
		now = "" // a step can have closed it
	} else if err != nil {
		return fmt.Errorf("check what volume %s holds: %w", m.volume(), err)
	}
	return f.update(ctx, m, func(vol *types.Volume, init *types.VolumeInit) {
		dir, ok := init.Dirs[m.sub()]
		if !ok && m.ReadOnly {
			dir.Used, ok = true, true // it says nothing about what is there
		}
		if !m.ReadOnly {
			dir.Left = now
		}
		dir.StepsDone = slices.Clone(dir.StepsDone)
		change(&dir)
		if ok { // else a main container has started meanwhile
			init.Dirs[m.sub()] = dir
		}
		if !dir.Used { // what was reported was about what it held before
			vol.InitReported = maps.Clone(vol.InitReported)
			delete(vol.InitReported, initializedKey(f.service, m.sub()))
		}
	})
}

// of returns the mounts that tell whether step ran: those it can write to. A
// read-only one can be shared with instances that still need the step, so it
// counts only if there is no other.
func (f *freshVolumes) of(step types.InitStep) []*initMount {
	var all, writable []*initMount
	for _, m := range f.mounts {
		if !m.uses(step) {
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

// skip says why a freshVolume step must not run now, or "" if it should. held
// means that a directory may not be initialized, and news that nobody was told.
func (f *freshVolumes) skip(ctx context.Context, step types.InitStep) (reason string, held, news bool, err error) {
	id, err := initStepID(step)
	if err != nil {
		return "", false, false, err
	}
	mounts := f.of(step)
	var initialized, done, used, fresh *initMount
	var places []string
	for _, m := range mounts {
		if err := f.checkWriter(ctx, m); err != nil {
			return "", false, false, err
		}
		places = append(places, m.place())
		switch {
		case m.initialized:
			initialized = m
			continue
		case m.used != "":
			used = m
		case slices.Contains(m.stepsDone, id):
			if done == nil || !m.empty {
				done = m
			}
			continue
		default:
			fresh = m
		}
		news = news || m.unread || !slices.Contains(m.reported, id) // unread, it can have been emptied since
	}
	todo := cmp.Or(fresh, used)
	switch {
	case todo == nil && initialized != nil:
		return fmt.Sprintf("freshVolume: %s already initialised for %s", initialized.volume(), volumeKey(f.service)), false, false, nil
	case todo == nil && done != nil:
		return "freshVolume: it finished in an earlier attempt", false, false, nil
	case initialized != nil:
		reason = fmt.Sprintf("%s isn't marked as initialized, but %s already is, and the step could erase data there. "+
			"To initialize only the first one, use a step that names it under volumes", todo.place(), initialized.place())
	case used != nil:
		empty := "it first"
		if len(places) > 1 {
			empty = "everything it uses first: " + strings.Join(places, ", ")
		}
		if used.unread {
			empty += ", and make it readable to runed"
		}
		reason = fmt.Sprintf("%s %s, and the step could erase data there. To run the step, empty %s", used.place(), used.used, empty)
	case done != nil && !done.empty:
		return "", false, false, f.halfInitialized(done, fmt.Sprintf("holds what init step %q left there, but the step hasn't run on %s", step.Name, fresh.place()))
	default:
		return "", false, false, nil
	}
	for _, m := range mounts {
		m.held = true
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
		if err := f.takeStock(ctx, m, func(dir *types.DirInit) {
			if !slices.Contains(dir.StepsDone, id) {
				dir.StepsDone = append(dir.StepsDone, id)
			}
		}); err != nil {
			return err
		}
	}
	return nil
}

// finish marks what the steps ran on as initialized.
func (f *freshVolumes) finish(ctx context.Context) error {
	return f.c.beforeMain(ctx, f.instance, f)
}

// beforeMain ends, where the main container can write, every service's claim
// that only init steps have written there. The container must not start if that
// fails: a step could then run on its data later.
// f is nil if the instance's service has no init steps.
func (c *Controller) beforeMain(ctx context.Context, instance *types.Instance, f *freshVolumes) error {
	if instance.Metadata == nil {
		return nil
	}
	for _, rm := range instance.Metadata.VolumeMounts {
		if rm.VolumeName == "" {
			continue
		}
		m := &initMount{ResolvedVolumeMount: rm, ns: initVolumeNamespace(instance, rm)}
		var vol types.Volume
		err := c.store.UpdateFunc(ctx, types.ResourceTypeVolume, m.ns, m.VolumeName, &vol, func() error {
			own, changed := "", false
			if f != nil {
				own, changed = initializingKey(f.service), f.settle(&vol, m.volume())
			}
			if len(vol.Initializing) == 0 && !changed {
				return store.ErrSkipUpdate
			}
			vol.Initializing = stillInitializing(vol.Initializing, own, m)
			return nil
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("record on volume %s that the service starts: %w", m.volume(), err)
		}
	}
	return nil
}

// settle marks what f mounts of vol as initialized or, where a step was skipped
// that should have run, its steps as reported. It tells whether it changed vol.
func (f *freshVolumes) settle(vol *types.Volume, name string) bool {
	changed := false
	older := onlyVolumeKey(vol, f.service)
	for _, m := range f.mounts {
		key := initializedKey(f.service, m.sub())
		if _, ok := vol.InitializedFor[key]; ok || m.volume() != name {
			continue
		}
		held := slices.ContainsFunc(f.mounts, func(o *initMount) bool { return o.held && o.place() == m.place() })
		ran := len(vol.Initializing[initializingKey(f.service)].Dirs[m.sub()].StepsDone) > 0
		if (ran && !held) || (m.initialized && older) {
			setInitializedFor(vol, time.Now().UTC(), key, volumeKey(f.service))
			changed = true
		}
		if held && keepFromOlder(vol, f.service) {
			changed = true
		}
		if steps := f.stepsOn(m); held && !slices.Equal(vol.InitReported[key], steps) {
			vol.InitReported = maps.Clone(vol.InitReported)
			if vol.InitReported == nil {
				vol.InitReported = map[string][]string{}
			}
			vol.InitReported[key] = steps
			changed = true
		}
	}
	return changed
}

// stepsOn identifies the freshVolume steps that mount m's directory.
func (f *freshVolumes) stepsOn(m *initMount) []string {
	var ids []string
	for _, step := range f.service.InitSteps {
		if id, err := initStepID(step); err == nil && slices.ContainsFunc(f.mounts, func(o *initMount) bool { return o.place() == m.place() && o.uses(step) }) {
			ids = append(ids, id)
		}
	}
	return ids
}

// stillInitializing is what remains of begun once the main container of
// the service with the key own starts with the mount m.
func stillInitializing(begun map[string]types.VolumeInit, own string, m *initMount) map[string]types.VolumeInit {
	left := map[string]types.VolumeInit{}
	for key, init := range begun {
		init = cloneInit(init)
		maps.DeleteFunc(init.Dirs, func(sub string, _ types.DirInit) bool {
			return (key == own && sub == m.sub()) || (!m.ReadOnly && pathsOverlap(sub, m.sub()))
		})
		if len(init.Dirs) > 0 {
			left[key] = init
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
