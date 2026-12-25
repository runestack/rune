package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type instanceServer struct {
	generated.UnimplementedInstanceServiceServer
	instances []*generated.Instance
}

func (s instanceServer) ListInstances(context.Context, *generated.ListInstancesRequest) (*generated.ListInstancesResponse, error) {
	return &generated.ListInstancesResponse{Instances: s.instances}, nil
}

func kept(name, message string, generation int32, ago time.Duration) *generated.Instance {
	created := time.Now().Add(-ago - time.Minute).UTC().Format(time.RFC3339)
	return &generated.Instance{Id: "id-" + name, Name: name, Namespace: "prod", ServiceName: "web", CreatedAt: created, UpdatedAt: created,
		Status: generated.InstanceStatus_INSTANCE_STATUS_FAILED, StatusMessage: message, FailureReason: "failure",
		FailedAt: time.Now().Add(-ago).UTC().Format(time.RFC3339), Metadata: &generated.InstanceMetadata{Generation: generation}}
}

// A cast that waited out a pause saw no crash; the newest record of the
// version it cast says how its instance ended, also once the pause is over.
func TestCast_ShowsTheLastFailureWhenItTimedOut(t *testing.T) {
	verify := status.Error(codes.DeadlineExceeded, "release verify: service web did not become ready")
	for name, tc := range map[string]struct {
		during func(*crashServer) // what happens while it is cast
		want   []string
		absent []string
	}{
		"none shown": {func(*crashServer) {}, []string{"✗ web-b: its container exited with code 4\n"},
			[]string{"code 7", "code 9"}},
		"one shown": {func(c *crashServer) { c.emit(crash("web-c", 3, 2)) }, []string{"✗ web-c: its container exited with code 3"},
			[]string{"code 4"}},
	} {
		t.Run(name, func(t *testing.T) {
			crashes := newCrashServer()
			crashes.services["prod/web"] = &generated.ServiceMetadata{TemplateGeneration: 2}
			s, file := startCrashServer(t, crashes, func(srv *grpc.Server) {
				generated.RegisterInstanceServiceServer(srv, instanceServer{instances: []*generated.Instance{
					kept("web-a", "its container exited with code 7; replaced at once", 2, time.Hour),
					kept("web-b", "its container exited with code 4; replaced at 2026-01-01T10:00:00Z, after 3 failures in a row", 2, time.Minute),
					kept("web-old", "its container exited with code 9; replaced at once", 1, time.Second),
				}})
			})
			s.during = func() error { tc.during(crashes); return verify }
			out := stripANSI(captureStdout(t, func() {
				assert.Error(t, runCast(context.Background(), []string{file}, optsNS("prod", &castOptions{timeoutStr: "10s", yes: true})))
			}))
			for _, want := range tc.want {
				assert.Equal(t, 1, strings.Count(out, want), "%q in:\n%s", want, out)
			}
			for _, absent := range tc.absent {
				assert.NotContains(t, out, absent)
			}
		})
	}
}

// Only a cast that waited for its services and timed out has a pause to show.
func TestCastWaited(t *testing.T) {
	assert.True(t, castWaited(castError{client.ErrCastTimeout}))
	assert.True(t, castWaited(errors.New("release verify: service api entered Failed")))
	assert.False(t, castWaited(client.ErrPlanChanged))
	assert.False(t, castWaited(errors.New("permission denied")))
	assert.False(t, castWaited(nil))
}

func TestHowItEnded(t *testing.T) {
	at := time.Now()
	for msg, want := range map[string]string{
		"its container exited with code 4; replaced at 2026-01-01T10:00:00Z, after 3 failures in a row": "its container exited with code 4",
		"its health check failed; replaced at once":                                                     "its health check failed",
		"Preserved for postmortem after failure":                                                        "",
	} {
		inst := &types.Instance{Status: types.InstanceStatusFailed, FailedAt: &at, StatusMessage: msg}
		assert.Equal(t, want, inst.HowItEnded(), msg)
	}
	running := &types.Instance{Status: types.InstanceStatusRunning, StatusMessage: "its container exited with code 4; replaced at once"}
	assert.Empty(t, running.HowItEnded())
}
