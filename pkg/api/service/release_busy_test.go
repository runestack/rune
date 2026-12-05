package service

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// holdingOrch blocks the first CreateService until release closes, holding
// a cast mid-apply.
type holdingOrch struct {
	*orchestrator.FakeOrchestrator
	entered, release chan struct{}
	blocked          atomic.Bool
}

func (o *holdingOrch) CreateService(ctx context.Context, svc *types.Service) error {
	if o.blocked.CompareAndSwap(false, true) {
		close(o.entered)
		select {
		case <-o.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return o.FakeOrchestrator.CreateService(ctx, svc)
}

func webCastRequest(t *testing.T, detach bool) *generated.CastRequest {
	t.Helper()
	raw, err := json.Marshal(&types.Service{Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1})
	require.NoError(t, err)
	return &generated.CastRequest{Spec: &generated.ReleaseSpec{
		Name: "app", Namespace: "default", Detach: detach,
		Resources: []*generated.OwnerRef{{ResourceType: "service", Namespace: "default", Name: "web"}},
		Payloads:  &generated.RenderedPayloads{Services: map[string]string{"service/default/web": string(raw)}},
	}}
}

// CI retries on this message, so it reaches the client whole: no prefix,
// and a code the CLI prints verbatim.
func TestReleaseBusy_IsFailedPreconditionWithTheHoldersDetails(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	o := &holdingOrch{FakeOrchestrator: orchestrator.NewFakeOrchestrator(),
		entered: make(chan struct{}), release: make(chan struct{})}
	s := NewReleaseService(releasectl.NewController(o, st, log.NewTestLogger()), st, log.NewTestLogger())
	t.Cleanup(func() { close(o.release) })

	_, err := s.Cast(ctx, webCastRequest(t, true))
	require.NoError(t, err)
	<-o.entered

	const want = `^another cast of default/app is in progress \(revision 1, started \d+s ago\); retry when it finishes$`
	_, err = s.Cast(ctx, webCastRequest(t, false))
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Regexp(t, want, status.Convert(err).Message())

	_, err = s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Regexp(t, want, status.Convert(err).Message())
}
