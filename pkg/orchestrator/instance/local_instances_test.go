package instance

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// heldLister hands out its first listing only once released.
type heldLister struct {
	*runner.TestRunner
	held             atomic.Bool
	listed, released chan struct{}
}

func (r *heldLister) List(ctx context.Context, namespace string) ([]*types.Instance, error) {
	listed, err := r.TestRunner.List(ctx, namespace)
	if !r.held.Swap(true) {
		close(r.listed)
		<-r.released
	}
	return listed, err
}

type tablePublisher struct {
	seqPublisher
	last map[string]types.InstanceIdentity
}

func (p *tablePublisher) PublishLocalInstances(_ context.Context, _ string, table map[string]types.InstanceIdentity) error {
	p.last = table
	return nil
}

// Several containers start and stop at a time, and each change publishes the
// whole table.
func TestRepublishLocalInstances_KeepsTheNewestListing(t *testing.T) {
	ctx := context.Background()
	docker := &heldLister{TestRunner: runner.NewTestRunner(), listed: make(chan struct{}), released: make(chan struct{})}
	rm := manager.NewTestRunnerManager(nil)
	rm.SetDockerRunner(docker)
	rm.SetProcessRunner(runner.NewTestRunner())
	c := NewController(store.NewTestStore(), rm, log.NewTestLogger())
	published := &tablePublisher{seqPublisher: seqPublisher{log: &seqLog{}}}
	c.SetEndpointPublisher(published, "node")

	start := func(id, ip string) {
		require.NoError(t, docker.Create(ctx, &types.Instance{
			ID: id, Name: id, Namespace: "default", ServiceName: id, ContainerID: id,
			Metadata: &types.InstanceMetadata{ContainerIP: ip},
		}))
	}
	start("old", "10.0.0.1")
	var wg sync.WaitGroup
	wg.Go(func() { c.republishLocalInstances(ctx) })
	<-docker.listed
	start("new", "10.0.0.2")
	second := make(chan struct{})
	wg.Go(func() {
		defer close(second)
		c.republishLocalInstances(ctx)
	})
	select {
	case <-second:
	case <-time.After(100 * time.Millisecond): // it waits for the first
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	c.republishLocalInstances(cancelled) // doesn't wait
	close(docker.released)
	wg.Wait()
	assert.Contains(t, published.last, "10.0.0.2")
}
