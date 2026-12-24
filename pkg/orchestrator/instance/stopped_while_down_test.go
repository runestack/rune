package instance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type downFixture struct {
	ctx    context.Context
	st     *store.TestStore
	docker *runner.TestRunner
	c      *Controller
	pub    *capturePublisher
	svc    *types.Service
	since  time.Time
}

func newDownFixture(t *testing.T) *downFixture {
	t.Helper()
	f := &downFixture{ctx: context.Background(), st: store.NewTestStore(), docker: runner.NewTestRunner(),
		pub: &capturePublisher{}, since: time.Now()}
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(f.docker)
	rm.SetProcessRunner(runner.NewTestRunner())
	f.c = NewController(f.st, rm, log.NewLogger(), WithNodeID("node-1"))
	f.c.SetEndpointPublisher(f.pub, "node-1")
	f.svc = &types.Service{ID: "api", Name: "api", Namespace: "default", Runtime: "container",
		Status: types.ServiceStatusRunning, Ports: []types.ServicePort{{Name: "http", Port: 8080}}}
	require.NoError(t, f.st.CreateService(f.ctx, f.svc))
	return f
}

// seed records an instance as runed left it, and its container as Docker
// lists it now: listed "" is not listed at all.
func (f *downFixture) seed(t *testing.T, id string, listed types.InstanceStatus, edit ...func(*types.Instance)) {
	t.Helper()
	before := f.since.Add(-time.Hour)
	inst := &types.Instance{ID: id, Name: "api-" + id, Namespace: "default", ServiceName: "api", ServiceID: "api",
		NodeID: "node-1", ContainerID: "c-" + id, Status: types.InstanceStatusRunning,
		CreatedAt: before, UpdatedAt: before, ContainerEverCreatedAt: &before,
		Metadata: &types.InstanceMetadata{ContainerIP: "10.0.0." + id}}
	for _, e := range edit {
		e(inst)
	}
	require.NoError(t, f.st.CreateInstance(f.ctx, inst))
	if listed != "" {
		f.docker.Instances[id] = &types.Instance{ID: id, ContainerID: inst.ContainerID, Status: listed}
	}
}

func (f *downFixture) status(t *testing.T, id string) types.InstanceStatus {
	t.Helper()
	inst, err := f.st.GetInstanceByID(f.ctx, "default", id)
	require.NoError(t, err)
	return inst.Status
}

func (f *downFixture) published() []string {
	var ids []string
	for _, ep := range f.pub.eps {
		ids = append(ids, ep.InstanceID)
	}
	return ids
}

// After a reboot every container has stopped, and the records still say
// Running.
func TestMarkStoppedWhileDown_MarksEndedContainersAndWithdrawsTheirEndpoints(t *testing.T) {
	f := newDownFixture(t)
	f.seed(t, "1", types.InstanceStatusStopped)
	f.seed(t, "2", types.InstanceStatusFailed)
	f.seed(t, "3", "") // removed
	f.seed(t, "4", types.InstanceStatusRunning)
	f.seed(t, "5", types.InstanceStatusStopped, func(i *types.Instance) { i.Status = types.InstanceStatusStarting })

	changed, told, err := f.c.MarkStoppedWhileDown(f.ctx, f.since)
	require.NoError(t, err)
	require.True(t, told)
	require.Len(t, changed, 1)
	assert.Equal(t, "api", changed[0].Name)
	for _, id := range []string{"1", "2", "3", "5"} {
		inst, err := f.st.GetInstanceByID(f.ctx, "default", id)
		require.NoError(t, err)
		assert.Equal(t, types.InstanceStatusPending, inst.Status, id)
		assert.Equal(t, ReasonStoppedWhileDown, inst.StatusReason, id)
	}
	assert.Equal(t, types.InstanceStatusRunning, f.status(t, "4"))
	assert.Equal(t, []string{"4"}, f.published())
}

func TestMarkStoppedWhileDown_LeavesWhatItCannotBeSureOf(t *testing.T) {
	f := newDownFixture(t)
	f.seed(t, "paused", types.InstanceStatusRunning)
	f.docker.Instances["paused"].Status = "" // as Docker lists paused and restarting ones
	f.seed(t, "created", types.InstanceStatusPending)
	f.seed(t, "other-node", types.InstanceStatusStopped, func(i *types.Instance) { i.NodeID = "node-2" })
	f.seed(t, "new", types.InstanceStatusStopped, func(i *types.Instance) { i.CreatedAt = f.since.Add(time.Second) })
	f.seed(t, "healed", types.InstanceStatusStopped)
	f.docker.Instances["healed"].ContainerID = "another" // an init step's container has the same labels
	f.seed(t, "no-container", types.InstanceStatusStopped, func(i *types.Instance) { i.ContainerID = "" })
	f.seed(t, "terminating", types.InstanceStatusStopped, func(i *types.Instance) { i.Status = types.InstanceStatusTerminating })

	changed, told, err := f.c.MarkStoppedWhileDown(f.ctx, f.since)
	require.NoError(t, err)
	require.True(t, told)
	assert.Empty(t, changed)
	assert.Zero(t, f.pub.calls)
	for _, id := range []string{"paused", "created", "other-node", "new", "healed", "no-container"} {
		assert.Equal(t, types.InstanceStatusRunning, f.status(t, id), id)
	}
	assert.Equal(t, types.InstanceStatusTerminating, f.status(t, "terminating"))
}

// Not knowing is not knowing it stopped.
func TestMarkStoppedWhileDown_WritesNothingWhenDockerDoesNotAnswer(t *testing.T) {
	f := newDownFixture(t)
	f.seed(t, "1", types.InstanceStatusStopped)
	f.docker.ErrorToReturn = errors.New("Cannot connect to the Docker daemon")

	changed, told, err := f.c.MarkStoppedWhileDown(f.ctx, f.since)
	require.NoError(t, err)
	assert.False(t, told)
	assert.Empty(t, changed)
	assert.Equal(t, types.InstanceStatusRunning, f.status(t, "1"))
	assert.Zero(t, f.pub.calls)
}

// A record written after the list knows better than the list.
func TestMarkStoppedWhileDown_SkipsARecordWrittenSinceTheList(t *testing.T) {
	f := newDownFixture(t)
	f.seed(t, "1", types.InstanceStatusStopped, func(i *types.Instance) { i.UpdatedAt = time.Now().Add(time.Minute) })

	changed, _, err := f.c.MarkStoppedWhileDown(f.ctx, f.since)
	require.NoError(t, err)
	assert.Empty(t, changed)
	assert.Equal(t, types.InstanceStatusRunning, f.status(t, "1"))
}

// Its main container has run and may have written: for volumes it counts as
// the Running record it was, so no freshVolume step takes it for empty and no
// claim is given away.
func TestBeforeMain_AStoppedWhileDownRecordHasRun(t *testing.T) {
	for _, tc := range []struct {
		status types.InstanceStatus
		reason string
		want   bool
	}{
		{types.InstanceStatusPending, "", true},
		{types.InstanceStatusInitializing, "", true},
		{types.InstanceStatusPending, ReasonStoppedWhileDown, false},
		{types.InstanceStatusRunning, "", false},
	} {
		inst := &types.Instance{Status: tc.status, StatusReason: tc.reason}
		assert.Equal(t, tc.want, beforeMain(inst), "%s %q", tc.status, tc.reason)
	}
	vol := types.Volume{BoundClaim: "default/other"}
	assert.False(t, stillBinding(types.Instance{Namespace: "default", Name: "api-0",
		Status: types.InstanceStatusPending, StatusReason: ReasonStoppedWhileDown}, vol))
	assert.True(t, stillBinding(types.Instance{Namespace: "default", Name: "api-0",
		Status: types.InstanceStatusPending}, vol))
}

// A container created between the two reads is not taken for one that has
// gone: the record has changed since the store was read.
func TestMarkStoppedWhileDown_SkipsARecordChangedBetweenTheReads(t *testing.T) {
	f := newDownFixture(t)
	f.seed(t, "1", "")
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(&listHook{TestRunner: f.docker, before: func() {
		inst, err := f.st.GetInstanceByID(f.ctx, "default", "1")
		require.NoError(t, err)
		inst.ContainerID = "c-new"
		require.NoError(t, f.st.Update(f.ctx, types.ResourceTypeInstance, "default", "1", inst))
	}})
	rm.SetProcessRunner(runner.NewTestRunner())
	f.c = NewController(f.st, rm, log.NewTestLogger(), WithNodeID("node-1"))

	changed, told, err := f.c.MarkStoppedWhileDown(f.ctx, f.since)
	require.NoError(t, err)
	require.True(t, told)
	assert.Empty(t, changed)
	assert.Equal(t, types.InstanceStatusRunning, f.status(t, "1"))
}

type listHook struct {
	*runner.TestRunner
	before func()
}

func (r *listHook) List(ctx context.Context, namespace string) ([]*types.Instance, error) {
	r.before()
	return r.TestRunner.List(ctx, namespace)
}

// A table without Docker's containers would replace the published one and
// drop every identity in it.
func TestRepublishLocalInstances_KeepsTheTableWhenARunnerCannotList(t *testing.T) {
	f := newDownFixture(t)
	pub := &tablePublisher{seqPublisher: seqPublisher{log: &seqLog{}}}
	f.c.SetEndpointPublisher(pub, "node-1")
	f.docker.ErrorToReturn = errors.New("context deadline exceeded")

	f.c.republishLocalInstances(f.ctx)
	assert.Nil(t, pub.last)
}

// Docker hanging after the first list doesn't hold up runed's start, and
// what is published stays as it was.
func TestMarkStoppedWhileDown_DoesNotWaitForAHangingDocker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newDownFixture(t)
		f.seed(t, "1", types.InstanceStatusStopped)
		f.seed(t, "2", types.InstanceStatusRunning, func(i *types.Instance) { i.Metadata.ContainerIP = "" })
		hang := &hangingIP{TestRunner: f.docker}
		rm := manager.NewTestRunnerManager(nil)
		rm.SetDockerRunner(hang)
		rm.SetProcessRunner(runner.NewTestRunner())
		f.c = NewController(f.st, rm, log.NewTestLogger(), WithNodeID("node-1"))
		pub := &bothPublisher{capturePublisher: &capturePublisher{}}
		f.c.SetEndpointPublisher(pub, "node-1")

		start := time.Now()
		changed, told, err := f.c.MarkStoppedWhileDown(f.ctx, f.since)
		require.NoError(t, err)
		require.True(t, told)
		require.Len(t, changed, 1)
		assert.Equal(t, types.InstanceStatusPending, f.status(t, "1"))
		assert.LessOrEqual(t, time.Since(start), StoppedWhileDownListTimeout+time.Second)
		assert.True(t, hang.asked.Load(), "it asked Docker for an address")
		assert.Zero(t, pub.calls, "an endpoint set without the running instance")
		assert.Zero(t, pub.tables, "an identity table without the running instance")
	})
}

// hangingIP is a Docker that lists but never says a container's address.
type hangingIP struct {
	*runner.TestRunner
	asked atomic.Bool
}

func (r *hangingIP) InstanceIP(ctx context.Context, _ *types.Instance) (string, error) {
	r.asked.Store(true)
	<-ctx.Done()
	return "", ctx.Err()
}

type bothPublisher struct {
	*capturePublisher
	tables int
}

func (p *bothPublisher) PublishLocalInstances(context.Context, string, map[string]types.InstanceIdentity) error {
	p.tables++
	return nil
}
