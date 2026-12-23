package dataplane

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/networking/localinstances"
	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// webService may only dial db/infra.
func webService(t *testing.T, id string) *types.Service {
	t.Helper()
	return &types.Service{
		ID: id, Name: "web", Namespace: "prod", Status: types.ServiceStatusRunning,
		Ports:     []types.ServicePort{{Name: "http", Port: mustFreePort(t), TargetPort: 1234, Protocol: "tcp"}},
		Discovery: &types.ServiceDiscovery{VIP: "ignored"},
		NetworkPolicy: &types.ServiceNetworkPolicy{
			Egress: []types.EgressRule{{To: []types.NetworkPolicyPeer{{Service: "db", Namespace: "infra"}}}},
		},
	}
}

// deleting returns svc as stored mid-teardown, with the cleanup left to do.
func deleting(svc *types.Service, left ...types.FinalizerType) *types.Service {
	now := time.Now()
	out := *svc
	out.Status = types.ServiceStatusDeleted
	out.Metadata = &types.ServiceMetadata{DeletionTimestamp: &now, Finalizers: left}
	return &out
}

func sendUpdate(dp *Subsystem, svc *types.Service) {
	dp.handleServiceWatchEvent(context.Background(), store.WatchEvent{Type: store.WatchEventUpdated, Resource: svc})
}

// listWebInstance sets whether LocalInstances has an instance of prod/web.
func listWebInstance(dp *Subsystem, listed bool) {
	instances := map[string]types.InstanceIdentity{}
	if listed {
		instances["10.0.0.9"] = types.InstanceIdentity{InstanceID: "web-0", Service: "web", Namespace: "prod"}
	}
	publisher := localinstances.NewPublisher(dp.cfg.OrderedLog)
	if err := publisher.Update(context.Background(), "nodeA", instances); err != nil {
		panic(err)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if dp.LocalInstances().Size() == len(instances) {
			return
		}
	}
	panic("local instances not applied")
}

// webEgressDenied reports whether prod/web's rules stop it dialling another
// service.
func webEgressDenied(dp *Subsystem) bool {
	res := dp.evaluatePolicy("api-id", net.ParseIP("10.0.0.9"), net.ParseIP("10.96.0.1"), 8080, "tcp")
	return res.Decision == policy.DecisionDeny && res.Direction == policy.DirectionEgress
}

// wantForgotten waits until nothing is left of the service.
func wantForgotten(t *testing.T, dp *Subsystem, id string) {
	t.Helper()
	left := func() bool {
		dp.policyMu.RLock()
		defer dp.policyMu.RUnlock()
		_, meta := dp.svcMeta[id]
		_, retired := dp.retired[id]
		named := false
		for _, holder := range dp.serviceByName {
			named = named || holder == id
		}
		return meta || retired || named || dp.policies[id] != nil
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if !left() {
			return
		}
	}
	t.Fatalf("%s is still registered", id)
}

func TestServiceTeardown_PolicyCoversItsInstances(t *testing.T) {
	instances, volumes := types.FinalizerTypeInstanceCleanup, types.FinalizerTypeVolumeCleanup

	t.Run("instances leave before cleanup finishes", func(t *testing.T) {
		dp := startDataplane(t)
		svc := webService(t, "web-id")
		listWebInstance(dp, true)
		sendUpdate(dp, svc)
		sendUpdate(dp, deleting(svc, instances, volumes))
		if n := openListeners(dp)["web-id"]; n != 0 {
			t.Errorf("%d listeners still open", n)
		}
		if !webEgressDenied(dp) {
			t.Fatal("egress is open while the service drains")
		}
		// The table can miss a running container.
		listWebInstance(dp, false)
		listWebInstance(dp, true)
		if !webEgressDenied(dp) {
			t.Fatal("egress opened after the table missed the instance once")
		}
		listWebInstance(dp, false)
		sendUpdate(dp, deleting(svc, volumes))
		wantForgotten(t, dp, "web-id")
		// Volume cleanup reports its progress on the service.
		sendUpdate(dp, deleting(svc, volumes))
		wantForgotten(t, dp, "web-id")
	})

	t.Run("cleanup finishes but a container is still running", func(t *testing.T) {
		dp := startDataplane(t)
		svc := webService(t, "web-id")
		listWebInstance(dp, true)
		sendUpdate(dp, svc)
		sendUpdate(dp, deleting(svc, instances))
		sendUpdate(dp, deleting(svc))
		if !webEgressDenied(dp) {
			t.Fatal("egress is open for a container that is still running")
		}
		listWebInstance(dp, false)
		wantForgotten(t, dp, "web-id")
	})

	t.Run("a rollback undoes the delete", func(t *testing.T) {
		dp := startDataplane(t)
		svc := webService(t, "web-id")
		listWebInstance(dp, true)
		sendUpdate(dp, svc)
		sendUpdate(dp, deleting(svc))
		sendUpdate(dp, svc)
		listWebInstance(dp, false)
		listWebInstance(dp, true)
		if !webEgressDenied(dp) {
			t.Fatal("the restored service lost its policy")
		}
		if n := openListeners(dp)["web-id"]; n != 1 {
			t.Errorf("%d listeners, want 1", n)
		}
	})
}

// Policy is looked up by name, so a replacement's policy covers any instance
// the old service still has.
func TestServiceTeardown_ReplacementTakesOverTheName(t *testing.T) {
	setup := func(t *testing.T) (*Subsystem, *types.Service) {
		dp := startDataplane(t)
		old := webService(t, "old-id")
		listWebInstance(dp, true)
		sendUpdate(dp, old)
		sendUpdate(dp, deleting(old, types.FinalizerTypeInstanceCleanup))
		return dp, old
	}

	t.Run("with a policy", func(t *testing.T) {
		dp, old := setup(t)
		sendUpdate(dp, webService(t, "new-id"))
		wantForgotten(t, dp, "old-id")
		// The old service's remaining events must not touch the new one.
		sendUpdate(dp, deleting(old, types.FinalizerTypeInstanceCleanup))
		sendUpdate(dp, deleting(old))
		wantForgotten(t, dp, "old-id")
		if !webEgressDenied(dp) {
			t.Fatal("the new service lost its policy")
		}
	})

	t.Run("before the old one's delete is seen", func(t *testing.T) {
		dp := startDataplane(t)
		old := webService(t, "old-id")
		listWebInstance(dp, true)
		sendUpdate(dp, old)
		sendUpdate(dp, webService(t, "new-id"))
		sendUpdate(dp, deleting(old, types.FinalizerTypeInstanceCleanup))
		wantForgotten(t, dp, "old-id")
		if !webEgressDenied(dp) {
			t.Fatal("the new service lost its policy")
		}
	})

	t.Run("without one", func(t *testing.T) {
		dp, _ := setup(t)
		open := webService(t, "new-id")
		open.NetworkPolicy = nil
		sendUpdate(dp, open)
		wantForgotten(t, dp, "old-id")
		if webEgressDenied(dp) {
			t.Fatal("the old policy applies to the new service")
		}
	})
}

// teardownAfterList finishes prod/web's teardown just after it is listed.
type teardownAfterList struct{ store.Store }

func (s teardownAfterList) ListAll(ctx context.Context, rt types.ResourceType, out interface{}) error {
	err := s.Store.ListAll(ctx, rt, out)
	if err != nil || rt != types.ResourceTypeService {
		return err
	}
	var svc types.Service
	if err := s.UpdateFunc(ctx, rt, "prod", "web", &svc, func() error {
		svc.Metadata.Finalizers = nil
		return nil
	}); err != nil {
		return err
	}
	return s.Delete(ctx, rt, "prod", "web")
}

func TestServiceTeardown_ResumedAtBoot(t *testing.T) {
	stored := func(t *testing.T) (store.Store, *types.Service) {
		st := store.NewTestStore()
		svc := webService(t, "web-id")
		if err := st.Create(context.Background(), types.ResourceTypeService, "prod", "web",
			deleting(svc, types.FinalizerTypeInstanceCleanup)); err != nil {
			t.Fatal(err)
		}
		return st, svc
	}

	t.Run("still draining", func(t *testing.T) {
		st, _ := stored(t)
		dp := startDataplaneWithStore(t, st)
		listWebInstance(dp, true)
		if n := openListeners(dp)["web-id"]; n != 0 {
			t.Errorf("%d listeners opened for a deleted service", n)
		}
		if dp.PolicyFor("web-id") == nil {
			t.Error("its policy isn't registered")
		}
		if !webEgressDenied(dp) {
			t.Fatal("egress is open while the service drains")
		}
		listWebInstance(dp, false)
		var svc types.Service
		if err := st.UpdateFunc(context.Background(), types.ResourceTypeService, "prod", "web", &svc, func() error {
			svc.Metadata.Finalizers = nil
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		wantForgotten(t, dp, "web-id")
	})

	t.Run("finishes while the agent starts", func(t *testing.T) {
		st, _ := stored(t)
		dp := startDataplaneWithStore(t, teardownAfterList{st})
		wantForgotten(t, dp, "web-id")
	})
}

// An event can arrive after the service has left the store. Its copy still
// lists the instance cleanup, and no later event says that it finished.
func TestServiceTeardown_EventAfterTheServiceIsGone(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*Subsystem, store.Store, *types.Service) {
		st := store.NewTestStore()
		dp := startDataplaneWithStore(t, st)
		return dp, st, deleting(webService(t, "old-id"), types.FinalizerTypeInstanceCleanup)
	}

	t.Run("its policy is dropped", func(t *testing.T) {
		dp, _, late := setup(t)
		sendUpdate(dp, late)
		wantForgotten(t, dp, "old-id")
	})

	t.Run("its policy stays while a container is left", func(t *testing.T) {
		dp, _, late := setup(t)
		listWebInstance(dp, true)
		sendUpdate(dp, late)
		if !webEgressDenied(dp) || dp.PolicyFor("old-id") == nil {
			t.Fatal("egress is open for a container that is still running")
		}
		listWebInstance(dp, false)
		wantForgotten(t, dp, "old-id")
	})

	t.Run("a replacement has its name", func(t *testing.T) {
		dp, st, late := setup(t)
		if err := st.Create(ctx, types.ResourceTypeService, "prod", "web", webService(t, "new-id")); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the replacement registers", func() bool { return dp.PolicyFor("new-id") != nil })
		sendUpdate(dp, late)
		wantForgotten(t, dp, "old-id")
		if dp.PolicyFor("new-id") == nil {
			t.Fatal("the new service lost its policy")
		}
	})
}
