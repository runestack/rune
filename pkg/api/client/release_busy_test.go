package client

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type busyReleaseSvc struct {
	generated.ReleaseServiceClient
	err error
}

func (s busyReleaseSvc) Cast(context.Context, *generated.CastRequest, ...grpc.CallOption) (*generated.CastResponse, error) {
	return nil, s.err
}

func (s busyReleaseSvc) DeleteRelease(context.Context, *generated.DeleteReleaseRequest, ...grpc.CallOption) (*generated.DeleteReleaseResponse, error) {
	return nil, s.err
}

// `rune cast` and `rune release delete` print the server's busy message as
// the whole error, so a CI log shows what to wait for.
func TestReleaseBusy_PrintedVerbatim(t *testing.T) {
	const msg = "another cast of default/app is in progress (revision 3, started 12s ago); retry when it finishes"
	rc := &ReleaseClient{
		client: &Client{options: &ClientOptions{CallTimeout: time.Second}},
		logger: log.NewTestLogger(),
		svc:    busyReleaseSvc{err: status.Error(codes.FailedPrecondition, msg)},
	}

	_, _, err := rc.Cast(release.ReleaseSpec{Name: "app", Namespace: "default"}, CastPayloads{}, time.Second)
	assert.EqualError(t, err, msg)
	_, _, err = rc.DeleteRelease("default", "app", false, false)
	assert.EqualError(t, err, msg)
}

func TestCast_SaysThatItTimedOut(t *testing.T) {
	rc := &ReleaseClient{
		client: &Client{options: &ClientOptions{CallTimeout: time.Second}},
		logger: log.NewTestLogger(),
		svc:    busyReleaseSvc{err: status.Error(codes.DeadlineExceeded, "stream terminated by RST_STREAM with error code: CANCEL")},
	}
	_, _, err := rc.Cast(release.ReleaseSpec{Name: "app", Namespace: "default"}, CastPayloads{}, 90*time.Second)
	assert.ErrorIs(t, err, ErrCastTimeout)
	assert.EqualError(t, err, "cast timed out after 1m30s")
	_, _, err = rc.Cast(release.ReleaseSpec{Name: "app", Namespace: "default"}, CastPayloads{}, 0)
	assert.EqualError(t, err, "cast timed out after 1s", "the default")
}
