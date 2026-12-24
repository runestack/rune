package orchestrator

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// wiredFirst is a runner manager that fails the test if a container is
// created before the node's DNS is set. SetDNSInjection lingers so that a
// create already on its way gets there: a Start that reconciles first is
// caught here, and one that wires first has nothing to wait for but the
// timeout.
type wiredFirst struct {
	manager.IRunnerManager // only what is defined below may be called
	runner                 runner.Runner
	creates                chan struct{}
	servers                []string
	early                  bool
}

func (m *wiredFirst) GetDockerRunner() (runner.Runner, error)                  { return m.runner, nil }
func (m *wiredFirst) GetProcessRunner() (runner.Runner, error)                 { return m.runner, nil }
func (m *wiredFirst) GetInstanceRunner(*types.Instance) (runner.Runner, error) { return m.runner, nil }
func (m *wiredFirst) GetServiceRunner(*types.Service) (runner.Runner, error)   { return m.runner, nil }

func (m *wiredFirst) SetDNSInjection(servers, _ []string) {
	select {
	case <-m.creates:
		m.early = true
	case <-time.After(300 * time.Millisecond):
	}
	m.servers = servers
}

// countingRunner records the host path each created instance got its volume
// from.
type countingRunner struct {
	*runner.TestRunner
	creates chan struct{}
	source  chan string
}

type nodeFake struct {
	published chan string // node IDs
}

func (nodeFake) MountTargetFor(string) (string, bool) { return "/mnt/data", true }
func (nodeFake) PublishService(context.Context, *types.Service, []types.Endpoint) error {
	return nil
}
func (f nodeFake) PublishLocalInstances(_ context.Context, nodeID string, _ map[string]types.InstanceIdentity) error {
	select {
	case f.published <- nodeID:
	default:
	}
	return nil
}

func (r *countingRunner) Create(ctx context.Context, instance *types.Instance) error {
	err := r.TestRunner.Create(ctx, instance)
	for _, m := range instance.Metadata.VolumeMounts {
		r.source <- m.Source
	}
	r.creates <- struct{}{}
	return err
}

// The service is already stored, as after a reboot, so the very first
// reconcile creates its container. The node's wiring must be in place by
// then, whatever Start does in between.
func TestStart_WiresTheNodeBeforeTheFirstContainer(t *testing.T) {
	ctx := context.Background()
	st := store.NewBadgerStore(log.NewTestLogger())
	require.NoError(t, st.Open(t.TempDir()))
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.Create(ctx, types.ResourceTypeService, "default", "web", &types.Service{
		ID: "svc", Name: "web", Namespace: "default", Image: "app:v1",
		Runtime: types.RuntimeTypeContainer, Scale: 1, Metadata: &types.ServiceMetadata{Generation: 1},
		Ports:   []types.ServicePort{{Name: "http", Port: 80}},
		Volumes: []types.VolumeMount{{Name: "data", MountPath: "/data", Claim: &types.VolumeClaim{Name: "data"}}},
	}))
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		ID: "data", Name: "data", Namespace: "default", Handle: "cloud-id", Status: types.VolumeStatusAvailable,
	}))

	creates, source := make(chan struct{}, 16), make(chan string, 16)
	fake := nodeFake{published: make(chan string, 1)}
	mgr := &wiredFirst{runner: &countingRunner{TestRunner: runner.NewTestRunner(), creates: creates, source: source}, creates: creates}
	o, err := NewOrchestrator(OrchestratorOptions{Store: st, Logger: log.NewTestLogger(), RunnerManager: mgr})
	require.NoError(t, err)
	assert.False(t, o.BindsVolumes())

	require.NoError(t, o.Start(ctx, wiring.Node{
		ID: "node-a", Publisher: fake, Mounts: fake, DNSServers: []string{"172.17.0.1"}, DNSSearch: []string{"rune."},
	}))
	t.Cleanup(func() { _ = o.Stop() })

	assert.False(t, mgr.early, "a container was created before the node was wired")
	assert.Equal(t, []string{"172.17.0.1"}, mgr.servers)
	assert.True(t, o.BindsVolumes())
	select {
	case <-creates:
	case <-time.After(10 * time.Second):
		t.Fatal("no container was created, so the order was not tested")
	}
	assert.Equal(t, "/mnt/data", <-source, "the volume's path comes from the node")
	select {
	case id := <-fake.published:
		assert.Equal(t, "node-a", id)
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was published")
	}
}
