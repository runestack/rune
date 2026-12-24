package service

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/authz"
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

	const want = `^another cast of default/app is in progress \(revision 1, started \d+s ago\); retry when it finishes, ` +
		"or stop it with `rune release cancel app -n default --revision 1`$"
	_, err = s.Cast(ctx, webCastRequest(t, false))
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Regexp(t, want, status.Convert(err).Message())

	_, err = s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.Regexp(t, want, status.Convert(err).Message())
}

func TestCancelRelease_Answers(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	o := &holdingOrch{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), entered: make(chan struct{}), release: make(chan struct{})}
	ctl := releasectl.NewController(o, st, log.NewTestLogger())
	ctl.SetAdmission(authz.NewGate(onlyDeployer{}))
	s := NewReleaseService(ctl, st, log.NewTestLogger())
	req := &generated.CancelReleaseRequest{Namespace: "default", Name: "app"}
	deployer := authctx.WithSubject(ctx, "deployer")

	_, err := s.CancelRelease(deployer, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, "no cast of default/app is in progress", status.Convert(err).Message())

	waiting := make(chan error, 1)
	go func() {
		_, err := s.Cast(deployer, webCastRequest(t, false))
		waiting <- err
	}()
	<-o.entered
	_, err = s.CancelRelease(authctx.WithSubject(ctx, "ci"), req)
	require.Equal(t, codes.PermissionDenied, status.Code(err))

	resp, err := s.CancelRelease(deployer, req)
	require.NoError(t, err)
	require.EqualValues(t, 1, resp.Revision)
	require.False(t, resp.RolledBack)
	err = <-waiting
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Equal(t, "cancelled by `rune release cancel`", status.Convert(err).Message(), "the CLI prints it as it is")
}

// deafOrch goes on when the cast is cancelled.
type deafOrch struct{ *holdingOrch }

func (o deafOrch) CreateService(ctx context.Context, svc *types.Service) error {
	return o.holdingOrch.CreateService(context.WithoutCancel(ctx), svc)
}

func TestCancelRelease_OnAFullDisk(t *testing.T) {
	ctx := context.Background()
	var free atomic.Uint64
	free.Store(100)
	st := store.OpenTestBadgerStore(t, &free)
	o := deafOrch{&holdingOrch{FakeOrchestrator: orchestrator.NewFakeOrchestrator(), entered: make(chan struct{}), release: make(chan struct{})}}
	s := NewReleaseService(releasectl.NewController(o, st, log.NewTestLogger()), st, log.NewTestLogger())
	req := &generated.CancelReleaseRequest{Namespace: "default", Name: "app"}

	go func() { _, _ = s.Cast(ctx, webCastRequest(t, false)) }()
	var resp *generated.CancelReleaseResponse
	require.Eventually(t, func() (ok bool) {
		var err error
		resp, err = s.CancelRelease(ctx, req)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	require.True(t, resp.Unrecorded, "it waited for space to write its release")

	free.Store(2000)
	cast := webCastRequest(t, true)
	cast.Spec.Atomic = true
	_, err := s.Cast(ctx, cast)
	require.NoError(t, err)
	<-o.entered
	free.Store(100)
	_, err = s.CancelRelease(ctx, req)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "its rollback waits for disk space")
	close(o.release)
}

type onlyDeployer struct{}

func (onlyDeployer) Authorize(_ context.Context, sub, _, _, _ string) (bool, error) {
	return sub == "deployer", nil
}
