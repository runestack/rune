package reconciler

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/health"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What the reconciler does with an instance whose container ended must not
// depend on whether runed marked it at start: same replacements, names,
// ordinals and volumes, init steps run as often, no create attempt used up and
// no restart counted.
func TestStoppedWhileDown_TakesTheSameWayAsBefore(t *testing.T) {
	for _, ended := range []types.InstanceStatus{types.InstanceStatusStopped, types.InstanceStatusFailed} {
		t.Run(string(ended), func(t *testing.T) {
			unmarked := afterEndedContainers(t, ended, false)
			marked := afterEndedContainers(t, ended, true)
			assert.Equal(t, unmarked, marked)
			assert.NotEmpty(t, unmarked)
		})
	}
}

func afterEndedContainers(t *testing.T, ended types.InstanceStatus, mark bool) []string {
	t.Helper()
	ctx, st, sr, r, svc := repairFixture(t, true)
	sr.stale = map[string]string{}
	svc.InitSteps = []types.InitStep{{Name: "migrate", Image: "app:v1", Command: "migrate"}}
	require.NoError(t, st.Update(ctx, types.ResourceTypeService, "default", svc.Name, svc))
	old := map[string]bool{}
	for _, inst := range liveInstances(t, ctx, st) {
		old[inst.Name] = true
		_, err := fmt.Sscanf(inst.Name, "api-%d", &inst.Ordinal)
		require.NoError(t, err)
		require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, &inst))
		sr.StatusResults[inst.ID] = ended
		listed := *sr.Instances[inst.ID]
		listed.Status = ended
		sr.Instances[inst.ID] = &listed
	}
	sr.CreatedInstances = nil
	if mark {
		changed, told, err := r.instanceController.MarkStoppedWhileDown(ctx, time.Now())
		require.NoError(t, err)
		require.True(t, told)
		require.Len(t, changed, 1)
		for _, inst := range liveInstances(t, ctx, st) {
			require.Equal(t, types.InstanceStatusPending, inst.Status)
		}
	}
	for range 3 {
		svc = reload(t, ctx, st, svc)
		require.NoError(t, r.reconcileService(ctx, svc))
	}

	var out []string
	for _, inst := range liveInstances(t, ctx, st) {
		var vols []string
		restarts := 0
		if inst.Metadata != nil {
			restarts = inst.Metadata.RestartCount
			for _, m := range inst.Metadata.VolumeMounts {
				vols = append(vols, m.VolumeName)
			}
		}
		name := "new name"
		if old[inst.Name] {
			name = inst.Name
		}
		out = append(out, fmt.Sprintf("%s ordinal=%d status=%s volumes=%v attempts=%d restarts=%d replaced=%v",
			name, inst.Ordinal, inst.Status, vols, inst.CreateAttempts, restarts, !old[inst.Name] || inst.ContainerID != "c-"+inst.Name))
	}
	slices.Sort(out)
	return append(out, fmt.Sprintf("created=%d init=%d", len(sr.CreatedInstances), len(sr.InitCalls)))
}

// endpointLog keeps every endpoint set published for the service, and whether
// runed's start had returned then: the API, ingress and dataplane open only
// after it.
type endpointLog struct {
	mu      sync.Mutex
	started bool
	sets    []publishedSet
}

type publishedSet struct {
	afterStart bool
	ids        []string
}

func (l *endpointLog) PublishService(_ context.Context, _ *types.Service, eps []types.Endpoint) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	set := publishedSet{afterStart: l.started}
	for _, ep := range eps {
		set.ids = append(set.ids, ep.InstanceID)
	}
	slices.Sort(set.ids)
	l.sets = append(l.sets, set)
	return nil
}

func (l *endpointLog) PublishLocalInstances(context.Context, string, map[string]types.InstanceIdentity) error {
	return nil
}

func (l *endpointLog) open() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.started = true
}

func (l *endpointLog) published() []publishedSet {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sets)
}

// startFixture is runed coming back to a service of three instances, each
// recorded Running and serving, whose containers Docker now lists as listed.
func startFixture(t *testing.T, listed types.InstanceStatus) (*Reconciler, *store.TestStore, *runner.TestRunner, *endpointLog, []string) {
	t.Helper()
	ctx, st, tr, _ := updateFixture(t)
	ic := instancectl.NewController(st, newRunnerManager(tr), log.NewTestLogger())
	eps := &endpointLog{}
	ic.SetEndpointPublisher(eps, ic.NodeID())
	r := New(st, ic, health.NewFakeController(), log.NewTestLogger())
	svc := updateSvc(t, ctx, st, 3, 1)
	var ids []string
	for i := range 3 {
		inst := seedInstance(t, ctx, st, tr, svc, generateInstanceName(svc, i), 1, time.Hour)
		inst.Metadata.ContainerIP = fmt.Sprintf("10.0.0.%d", i+1)
		inst.UpdatedAt = inst.CreatedAt
		require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))
		tr.StatusResults[inst.ID] = listed
		tr.Instances[inst.ID].Status = listed
		ids = append(ids, inst.ID)
	}
	return r, st, tr, eps, ids
}

func newRunnerManager(tr *runner.TestRunner) *manager.TestRunnerManager {
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(tr)
	rm.SetProcessRunner(tr)
	return rm
}

// After a reboot, no endpoint points to a stopped container once anyone can
// read them, and the service doesn't claim to run.
func TestStart_AfterARebootNoEndpointPointsToAStoppedContainer(t *testing.T) {
	r, st, tr, eps, old := startFixture(t, types.InstanceStatusStopped)
	// Until the test has looked, so that no replacement can run by then.
	hold := &holdCreate{TestRunner: tr, release: make(chan struct{})}
	useRunner(r, st, hold)
	r.instanceController.(*instancectl.Controller).SetEndpointPublisher(eps, types.LocalNodeIDFallback)
	require.NoError(t, r.Start(context.Background()))
	eps.open()
	svc := reload(t, context.Background(), st, &types.Service{Namespace: "default", Name: "api"})
	assert.NotEqual(t, types.ServiceStatusRunning, svc.Status, "right after start")
	close(hold.release)
	defer r.Stop()

	require.Eventually(t, func() bool {
		for _, inst := range liveInstances(t, context.Background(), st) {
			if slices.Contains(old, inst.ID) {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond, "the reconciler replaces them")

	// What the dataplane reads when it opens is the last set published
	// before; without one, it would be the set from before the reboot.
	sets := eps.published()
	readable := slices.IndexFunc(sets, func(s publishedSet) bool { return s.afterStart })
	if readable < 0 {
		readable = len(sets)
	}
	require.Positive(t, readable, "withdrawn before start returned")
	for i, set := range sets[readable-1:] {
		for _, id := range set.ids {
			assert.NotContains(t, old, id, "set %d %v", readable-1+i, set.ids)
		}
	}
}

// An ordinary restart leaves running containers alone: not one endpoint
// disappears, not even for a moment.
func TestStart_AnOrdinaryRestartWithdrawsNoEndpoint(t *testing.T) {
	r, st, _, eps, old := startFixture(t, types.InstanceStatusRunning)
	require.NoError(t, r.Start(context.Background()))
	eps.open()
	time.Sleep(500 * time.Millisecond) // the first reconcile of every service
	r.Stop()

	for i, set := range eps.published() {
		assert.Equal(t, old, set.ids, "set %d", i)
	}
	for _, inst := range liveInstances(t, context.Background(), st) {
		assert.Equal(t, types.InstanceStatusRunning, inst.Status, inst.ID)
	}
}

// Without an answer from Docker runed starts with the records as they are,
// and checks once Docker answers.
func TestStart_ChecksOnceDockerAnswers(t *testing.T) {
	defer func(d time.Duration) { startupRetryInterval = d }(startupRetryInterval)
	startupRetryInterval = 10 * time.Millisecond
	r, st, tr, eps, _ := startFixture(t, types.InstanceStatusStopped)
	down := &dockerDown{TestRunner: tr}
	refused := errors.New("Cannot connect to the Docker daemon")
	down.err.Store(&refused)
	useRunner(r, st, down)
	r.instanceController.(*instancectl.Controller).SetEndpointPublisher(eps, types.LocalNodeIDFallback)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); r.wg.Wait() }()

	r.checkStoppedWhileDown(ctx, time.Now())
	time.Sleep(50 * time.Millisecond)
	for _, inst := range liveInstances(t, ctx, st) {
		assert.Equal(t, types.InstanceStatusRunning, inst.Status, "while Docker doesn't answer")
	}
	assert.Empty(t, eps.published())

	down.err.Store(nil)
	require.Eventually(t, func() bool {
		for _, inst := range liveInstances(t, ctx, st) {
			if inst.Status != types.InstanceStatusPending {
				return false
			}
		}
		return len(eps.published()) > 0 // published after the records are written
	}, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []publishedSet{{}}, eps.published())
}

// A full disk doesn't keep runed from starting: it starts as before, and
// checks once there is room.
func TestStart_AFullDiskHoldsNothingUp(t *testing.T) {
	defer func(d time.Duration) { startupRetryInterval = d }(startupRetryInterval)
	startupRetryInterval = 10 * time.Millisecond
	r, st, tr, _, _ := startFixture(t, types.InstanceStatusStopped)
	full := &refuseInstances{TestStore: st}
	full.armed.Store(true)
	useRunner(r, full, tr)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() { cancel(); r.wg.Wait() }()

	r.checkStoppedWhileDown(ctx, time.Now())
	time.Sleep(50 * time.Millisecond) // the retries are refused too
	for _, inst := range liveInstances(t, ctx, st) {
		assert.Equal(t, types.InstanceStatusRunning, inst.Status, "on a full disk")
	}
	full.armed.Store(false)
	require.Eventually(t, func() bool {
		for _, inst := range liveInstances(t, ctx, st) {
			if inst.Status != types.InstanceStatusPending {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)
}

// refuseInstances refuses instance writes for space while armed.
type refuseInstances struct {
	*store.TestStore
	armed atomic.Bool
}

func (s *refuseInstances) UpdateFunc(ctx context.Context, rt types.ResourceType, ns, name string, target interface{}, mutate func() error, opts ...store.UpdateOption) error {
	if rt == types.ResourceTypeInstance && s.armed.Load() {
		return fmt.Errorf("update instance: %w", store.ErrDiskSpace)
	}
	return s.TestStore.UpdateFunc(ctx, rt, ns, name, target, mutate, opts...)
}

// holdCreate creates no container until released.
type holdCreate struct {
	*runner.TestRunner
	release chan struct{}
}

func (h *holdCreate) Create(ctx context.Context, inst *types.Instance) error {
	select {
	case <-h.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return h.TestRunner.Create(ctx, inst)
}

// dockerDown is a Docker that may not answer.
type dockerDown struct {
	*runner.TestRunner
	err atomic.Pointer[error]
}

func (d *dockerDown) List(ctx context.Context, namespace string) ([]*types.Instance, error) {
	if err := d.err.Load(); err != nil {
		return nil, *err
	}
	return d.TestRunner.List(ctx, namespace)
}

// After a reboot, a dependent is started again as soon as before: its
// dependency's record, marked at start, counts as the Running one it was.
func TestDependenciesReady_AStoppedWhileDownDependencyCountsAsBefore(t *testing.T) {
	ctx := context.Background()
	st := setupStore(t)
	rec := New(st, instancectl.NewFakeController(), health.NewFakeController(), log.NewTestLogger())
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "db", &types.Service{Name: "db", Namespace: "default", Scale: 1}))
	api := &types.Service{Name: "api", Namespace: "default", Scale: 1,
		Dependencies: []types.DependencyRef{{Service: "db", Namespace: "default"}}}
	db := &types.Instance{ID: "db-1", Name: "db-1", Namespace: "default", ServiceName: "db",
		Status: types.InstanceStatusPending, StatusReason: instancectl.ReasonStoppedWhileDown}
	require.NoError(t, st.Create(ctx, types.ResourceTypeInstance, "default", db.ID, db))

	ready, err := rec.dependenciesReady(ctx, api)
	require.NoError(t, err)
	assert.True(t, ready)

	db.StatusReason = ""
	require.NoError(t, st.Update(ctx, types.ResourceTypeInstance, "default", db.ID, db))
	ready, err = rec.dependenciesReady(ctx, api)
	require.NoError(t, err)
	assert.False(t, ready, "one being created")
}
