package cmd

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// The wait follows the service's scale: a stop ends it, naming the command
// that starts the service again, and another scale changes what it counts.
func TestRestartScale(t *testing.T) {
	scale, changed, err := restartScale(&types.Service{Name: "web", Scale: 3}, 3, "prod")
	require.NoError(t, err)
	assert.Equal(t, 3, scale)
	assert.Empty(t, changed)

	for _, now := range []int{1, 5} {
		scale, changed, err = restartScale(&types.Service{Name: "web", Scale: now}, 3, "prod")
		require.NoError(t, err)
		assert.Equal(t, now, scale)
		assert.Contains(t, changed, "web was scaled to")
	}

	_, _, err = restartScale(&types.Service{Name: "web", Scale: 0}, 3, "prod")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the service was stopped")
	assert.Contains(t, err.Error(), "rune restart web -n prod")
}

func TestPhaseRenderer_SetTarget(t *testing.T) {
	var out bytes.Buffer
	r := newPhaseRendererFor("Restarting", 3, &out, false)
	r.start()
	r.setTarget(5)
	r.update(2, 3)
	r.finish(false, "")
	assert.Contains(t, out.String(), "2/5 ready")
}

// noInstances answers every instance list with none.
type noInstances struct {
	generated.UnimplementedInstanceServiceServer
}

func (noInstances) ListInstances(context.Context, *generated.ListInstancesRequest) (*generated.ListInstancesResponse, error) {
	return &generated.ListInstancesResponse{}, nil
}

// A restart that times out while runed is unreachable gives the last error,
// rather than only that it timed out; once runed answers again, it doesn't.
func TestWaitForRestartComplete_NamesTheLastError(t *testing.T) {
	for _, comesBack := range []bool{false, true} {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := lis.Addr().String()
		srv := grpc.NewServer()
		go func() { _ = srv.Serve(lis) }()
		api, err := client.NewClient(&client.ClientOptions{Address: addr, DialTimeout: 5 * time.Second, CallTimeout: time.Second, Logger: log.NewTestLogger()})
		require.NoError(t, err)
		srv.Stop()
		back := make(chan *grpc.Server, 1)
		if comesBack {
			time.AfterFunc(300*time.Millisecond, func() {
				again := grpc.NewServer()
				generated.RegisterInstanceServiceServer(again, noInstances{})
				back <- again
				if lis, err := net.Listen("tcp", addr); err == nil {
					_ = again.Serve(lis)
				}
			})
		}

		var out bytes.Buffer
		err = waitForRestartComplete(api, "web", "prod", 2, 1, 4*time.Second, newPhaseRendererFor("Restarting", 1, &out, false))
		_ = api.Close()
		if comesBack {
			(<-back).Stop()
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "timed out after 4s waiting for restart to complete")
		if comesBack {
			assert.NotContains(t, err.Error(), "the last check failed", "runed answered again")
		} else {
			assert.Contains(t, err.Error(), "; the last check failed: ")
		}
		assert.Contains(t, out.String(), "restarting: failed in timeout")
	}
}

// keptFailed lists a replacement that serves and the Failed record that a
// health restart of the old version kept.
type keptFailed struct {
	generated.UnimplementedInstanceServiceServer
}

func (keptFailed) ListInstances(context.Context, *generated.ListInstancesRequest) (*generated.ListInstancesResponse, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	return &generated.ListInstancesResponse{Instances: []*generated.Instance{
		{Id: "new", Name: "web-a", ServiceName: "web", Status: generated.InstanceStatus_INSTANCE_STATUS_RUNNING,
			CreatedAt: now, UpdatedAt: now, Metadata: &generated.InstanceMetadata{Generation: 2}},
		{Id: "old", Name: "web-a", ServiceName: "web", Status: generated.InstanceStatus_INSTANCE_STATUS_FAILED,
			CreatedAt: now, UpdatedAt: now, FailedAt: now, Metadata: &generated.InstanceMetadata{Generation: 1}},
	}}, nil
}

// A Failed record kept after a health restart isn't waited for: nothing
// replaces it.
func TestWaitForRestartComplete_IgnoresAKeptFailedRecord(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterInstanceServiceServer(srv, keptFailed{})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	api, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), DialTimeout: 5 * time.Second, CallTimeout: time.Second, Logger: log.NewTestLogger()})
	require.NoError(t, err)
	defer func() { _ = api.Close() }()

	var out bytes.Buffer
	require.NoError(t, waitForRestartComplete(api, "web", "prod", 2, 1, 3*time.Second, newPhaseRendererFor("Restarting", 1, &out, false)))
}

// listed answers every instance list with these instances.
type listed struct {
	generated.UnimplementedInstanceServiceServer
	instances []*generated.Instance
}

func (l listed) ListInstances(context.Context, *generated.ListInstancesRequest) (*generated.ListInstancesResponse, error) {
	return &generated.ListInstancesResponse{Instances: l.instances}, nil
}

func restartAgainst(t *testing.T, instances ...*generated.Instance) error {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := grpc.NewServer()
	generated.RegisterInstanceServiceServer(srv, listed{instances: instances})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()
	api, err := client.NewClient(&client.ClientOptions{Address: lis.Addr().String(), DialTimeout: 5 * time.Second, CallTimeout: time.Second, Logger: log.NewTestLogger()})
	require.NoError(t, err)
	defer func() { _ = api.Close() }()
	var out bytes.Buffer
	return waitForRestartComplete(api, "web", "prod", 2, 1, 2*time.Second, newPhaseRendererFor("Restarting", 1, &out, false))
}

func keptRecord(name string, gen int32, failedAgo time.Duration, how string) *generated.Instance {
	at := time.Now().Add(-failedAgo).UTC().Format(time.RFC3339)
	return &generated.Instance{Id: name + at, Name: name, ServiceName: "web", Status: generated.InstanceStatus_INSTANCE_STATUS_FAILED,
		CreatedAt: at, UpdatedAt: at, FailedAt: at, StatusMessage: how + "; replaced at 2026-12-26T10:00:00Z, after 6 failures in a row",
		Metadata: &generated.InstanceMetadata{Generation: gen}}
}

// During a restart pause the record kept after the last failure is all there
// is, so a restart that timed out names it and how it ended; not one of the
// version before the restart.
func TestWaitForRestartComplete_NamesTheKeptFailure(t *testing.T) {
	err := restartAgainst(t, keptRecord("web-a", 2, time.Minute, "its container exited with code 1"), keptRecord("web-a", 2, time.Second, "its container exited with code 3"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "problem instances: web-a (Failed: its container exited with code 3; replaced at 2026-12-26T10:00:00Z, after 6 failures in a row) —")
	assert.NotContains(t, err.Error(), "code 1", "the newest of a slot")

	err = restartAgainst(t, keptRecord("web-a", 1, time.Second, "its container exited with code 3"))
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "problem instances", "from before the restart")

	now := time.Now().UTC().Format(time.RFC3339)
	err = restartAgainst(t, keptRecord("web-a", 2, time.Second, "its container exited with code 3"),
		&generated.Instance{Id: "next", Name: "web-a", ServiceName: "web", Status: generated.InstanceStatus_INSTANCE_STATUS_PENDING,
			CreatedAt: now, UpdatedAt: now, Metadata: &generated.InstanceMetadata{Generation: 2}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "problem instances: web-a (Pending) —", "once a slot, as it is now")

	err = restartAgainst(t, keptRecord("web-a", 2, time.Second, "its container exited with code 3"),
		&generated.Instance{Id: "ok", Name: "web-a", ServiceName: "web", Status: generated.InstanceStatus_INSTANCE_STATUS_RUNNING,
			CreatedAt: now, UpdatedAt: now, Metadata: &generated.InstanceMetadata{Generation: 2}},
		&generated.Instance{Id: "b", Name: "web-b", ServiceName: "web", Status: generated.InstanceStatus_INSTANCE_STATUS_PENDING,
			CreatedAt: now, UpdatedAt: now, Metadata: &generated.InstanceMetadata{Generation: 2}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "problem instances: web-b (Pending) —", "web-a serves again")

	var many []*generated.Instance
	for _, name := range []string{"web-a", "web-b", "web-c", "web-d", "web-e"} {
		many = append(many, keptRecord(name, 2, time.Second, "its container exited with code 3"))
	}
	err = restartAgainst(t, many...)
	require.Error(t, err)
	assert.Contains(t, err.Error(), ", 2 more —")
}

// A healthy replacement beside a record kept from before the restart is done.
func TestWaitForRestartComplete_AHealthyServiceWithAnOldRecord(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339)
	require.NoError(t, restartAgainst(t,
		&generated.Instance{Id: "new", Name: "web-a", ServiceName: "web", Status: generated.InstanceStatus_INSTANCE_STATUS_RUNNING,
			CreatedAt: now, UpdatedAt: now, Metadata: &generated.InstanceMetadata{Generation: 2}},
		keptRecord("web-a", 1, time.Second, "its container exited with code 3")))
}
