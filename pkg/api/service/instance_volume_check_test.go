package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// startFixture stores volume default/data (RWO, bound to boundNode for
// claim) and the given instances; it returns the service and the runner it
// starts containers on.
func startFixture(t *testing.T, boundNode, claim string, instances ...types.Instance) (*InstanceService, *runner.TestRunner) {
	t.Helper()
	ctx := context.Background()
	st := store.NewTestStore()
	if err := st.Create(ctx, types.ResourceTypeVolume, "default", "data", &types.Volume{
		Name: "data", Namespace: "default", AccessMode: types.AccessModeRWO, Status: types.VolumeStatusBound,
		BoundNode: boundNode, BoundClaim: claim, Handle: "/v",
	}); err != nil {
		t.Fatal(err)
	}
	for _, in := range instances {
		in.Namespace = "default"
		if err := st.Create(ctx, types.ResourceTypeInstance, "default", in.ID, &in); err != nil {
			t.Fatal(err)
		}
	}
	r := runner.NewTestRunner()
	return NewInstanceService(st, manager.NewTestRunnerManager(r), log.NewLogger()), r
}

// mountingData returns an instance on node that mounts default/data.
func mountingData(id, name, node string, st types.InstanceStatus, readOnly bool) types.Instance {
	return types.Instance{ID: id, Name: name, ServiceName: "api", NodeID: node, Status: st, Metadata: &types.InstanceMetadata{
		VolumeMounts: []types.ResolvedVolumeMount{
			{Name: "data", MountPath: "/data", VolumeName: "data", VolumeNamespace: "default", ReadOnly: readOnly},
		},
	}}
}

// toStart is the instance each test starts: default/api-1 on n1.
func toStart(st types.InstanceStatus, readOnly bool) types.Instance {
	return mountingData("id-1", "api-1", "n1", st, readOnly)
}

func startID1(svc *InstanceService) error {
	_, err := svc.StartInstance(context.Background(), &generated.InstanceActionRequest{Id: "id-1"})
	return err
}

func wantRefused(t *testing.T, err error, r *runner.TestRunner, msg string) {
	t.Helper()
	if st, ok := status.FromError(err); !ok || st.Code() != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition, got %v", err)
	}
	if !strings.Contains(err.Error(), msg) {
		t.Fatalf("message %q does not contain %q", err, msg)
	}
	if len(r.StartedInstances) != 0 {
		t.Fatal("the container was started")
	}
}

func TestStartInstance_RefusesWhileAnotherInstanceWritesTheVolume(t *testing.T) {
	svc, r := startFixture(t, "n1", "default/api-0",
		mountingData("id-0", "api-0", "n1", types.InstanceStatusRunning, false), toStart(types.InstanceStatusStopped, false))
	wantRefused(t, startID1(svc), r, "is in use by instance default/api-0 (Running) on node n1")
}

func TestStartInstance_OwnClaimStarts(t *testing.T) {
	svc, r := startFixture(t, "n1", "default/api-1",
		mountingData("id-0", "api-0", "n1", types.InstanceStatusFailed, false), toStart(types.InstanceStatusStopped, false))
	if err := startID1(svc); err != nil {
		t.Fatalf("start: %v", err)
	}
	if len(r.StartedInstances) != 1 {
		t.Fatal("the container was not started")
	}
}

// Started here, the container is invisible to later binds, so a writer may
// not start on a volume another instance has claimed, even a dead one: it
// would be a second writer once that one comes back.
func TestStartInstance_RefusesAWriterOnAnotherInstancesClaim(t *testing.T) {
	svc, r := startFixture(t, "n1", "default/api-0",
		mountingData("id-0", "api-0", "n1", types.InstanceStatusStalled, false), toStart(types.InstanceStatusStopped, false))
	wantRefused(t, startID1(svc), r, "is claimed by instance default/api-0")
}

func TestStartInstance_ReaderSharesWithAWriter(t *testing.T) {
	svc, r := startFixture(t, "n1", "default/api-0",
		mountingData("id-0", "api-0", "n1", types.InstanceStatusRunning, false), toStart(types.InstanceStatusStopped, true))
	if err := startID1(svc); err != nil {
		t.Fatalf("start: %v", err)
	}
	if len(r.StartedInstances) != 1 {
		t.Fatal("the container was not started")
	}
}

// A retired instance's replacement may hold or take its volumes.
func TestStartInstance_RefusesARetiredInstance(t *testing.T) {
	for _, st := range []types.InstanceStatus{types.InstanceStatusFailed, types.InstanceStatusDeleted} {
		svc, r := startFixture(t, "n1", "default/api-1", toStart(st, false))
		wantRefused(t, startID1(svc), r, "is "+string(st)+", so another instance may hold its volumes; `rune restart api -n default` instead")
	}
}

func TestStartInstance_RefusesAVolumeBoundElsewhere(t *testing.T) {
	svc, r := startFixture(t, "n2", "default/api-1", toStart(types.InstanceStatusStopped, false))
	wantRefused(t, startID1(svc), r, "is bound to node n2, not node n1 where this instance runs; `rune restart api -n default` instead")
}

// Without a binder volumes are never bound, and containers use them as is.
func TestStartInstance_UnboundVolumeStartsWithoutABinder(t *testing.T) {
	for _, binder := range []func() bool{nil, func() bool { return false }} {
		svc, r := startFixture(t, "", "", toStart(types.InstanceStatusStopped, false))
		svc.SetBindsVolumes(binder)
		if err := startID1(svc); err != nil {
			t.Fatalf("start: %v", err)
		}
		if len(r.StartedInstances) != 1 {
			t.Fatal("the container was not started")
		}
	}
}

// With a binder, an unbound volume is mounted on no node (a detach
// unmounts it), so the container would write to the node's own disk.
func TestStartInstance_RefusesAnUnboundVolumeWithABinder(t *testing.T) {
	svc, r := startFixture(t, "", "", toStart(types.InstanceStatusStopped, false))
	svc.SetBindsVolumes(func() bool { return true })
	wantRefused(t, startID1(svc), r, "volume default/data isn't bound; `rune restart api -n default` so it binds")
}

// An instance stored without a node is taken to run on the bound node, as
// types.VolumeUsers takes it.
func TestStartInstance_NoNodeIsTheBoundNode(t *testing.T) {
	in := toStart(types.InstanceStatusStopped, false)
	in.NodeID = ""
	svc, r := startFixture(t, "n1", "default/api-1", in)
	if err := startID1(svc); err != nil {
		t.Fatalf("start: %v", err)
	}
	if len(r.StartedInstances) != 1 {
		t.Fatal("the container was not started")
	}
}

func TestStartInstance_RefusesAMissingVolume(t *testing.T) {
	in := toStart(types.InstanceStatusStopped, false)
	in.Metadata.VolumeMounts[0].VolumeName = "gone"
	svc, r := startFixture(t, "n1", "default/api-1", in)
	wantRefused(t, startID1(svc), r, "volume default/gone no longer exists")
}

// A refused restart leaves the instance as it was rather than stopping it.
func TestRestartInstance_RefusedBeforeStopping(t *testing.T) {
	svc, r := startFixture(t, "n1", "default/api-0",
		mountingData("id-0", "api-0", "n1", types.InstanceStatusRunning, false), toStart(types.InstanceStatusRunning, false))
	_, err := svc.RestartInstance(context.Background(), &generated.InstanceActionRequest{Id: "id-1"})
	wantRefused(t, err, r, "is in use by instance default/api-0")
	if len(r.StoppedInstances) != 0 {
		t.Fatal("the instance was stopped")
	}
}

func TestRestartInstance_StopsAndStarts(t *testing.T) {
	svc, r := startFixture(t, "n1", "default/api-1", toStart(types.InstanceStatusRunning, false))
	if _, err := svc.RestartInstance(context.Background(), &generated.InstanceActionRequest{Id: "id-1"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if len(r.StoppedInstances) != 1 || len(r.StartedInstances) != 1 {
		t.Fatalf("stopped %v, started %v", r.StoppedInstances, r.StartedInstances)
	}
}

// The binder gets its node identity only after runed starts, so start asks
// whether volumes are bound each time rather than once at wiring.
func TestStartInstance_SeesTheBinderTurnOnAfterWiring(t *testing.T) {
	binds := false
	svc, r := startFixture(t, "", "", toStart(types.InstanceStatusStopped, false))
	svc.SetBindsVolumes(func() bool { return binds })
	if err := startID1(svc); err != nil {
		t.Fatalf("start before the binder is on: %v", err)
	}
	r.StartedInstances = nil
	binds = true
	wantRefused(t, startID1(svc), r, "isn't bound")
}

// Unlike a bind, a start never takes the claim, so a writer still binding
// would not see it: start refuses rather than leaving the claim to decide.
func TestStartInstance_RefusesWhileAWriterIsStillBinding(t *testing.T) {
	svc, r := startFixture(t, "n1", "default/api-1",
		mountingData("id-0", "api-0", "n1", types.InstanceStatusPending, false), toStart(types.InstanceStatusStopped, false))
	wantRefused(t, startID1(svc), r, "is in use by instance default/api-0 (Pending)")
}

func TestStartInstance_HidesSecretsInTheError(t *testing.T) {
	in := types.Instance{ID: "id-1", Name: "api-1", ServiceName: "api", NodeID: "n1", Status: types.InstanceStatusStopped,
		Environment: map[string]string{"PW": "hunter2-env", "PLAIN": "visible-value", "RUNE_INSTANCE_ID": "id-1-long"},
		Metadata:    &types.InstanceMetadata{SecretMounts: []types.ResolvedSecretMount{{Name: "m", Data: map[string]string{"pw": "hunter2-file"}}}}}
	svc, r := startFixture(t, "n1", "", in)
	if err := svc.store.Create(context.Background(), types.ResourceTypeService, "default", "api", &types.Service{
		ID: "api", Name: "api", Namespace: "default", StatusMessage: "before: hunter2-env",
		Env: map[string]string{"PW": "{{secret:s/pw}}", "PLAIN": "visible-value"},
	}); err != nil {
		t.Fatal(err)
	}
	r.ErrorToReturn = errors.New("id-1-long: PW=hunter2-env hunter2-file visible-value")
	const want = "id-1-long: PW=*** *** visible-value"
	if err := startID1(svc); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want it to contain %q", err, want)
	}
}
