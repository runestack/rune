package cmd

import (
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/networking/policy"
	"github.com/runestack/rune/pkg/types"
)

// A process-runtime service's egress rules are never applied, because
// the agent cannot resolve a process instance to a service identity.
// `rune get netpolicy` must not report default-deny egress for one.
func TestEgressUnenforcedReason(t *testing.T) {
	pol := &types.ServiceNetworkPolicy{
		Egress: []types.EgressRule{
			{To: []types.NetworkPolicyPeer{{Service: "db", Namespace: "infra"}}},
		},
	}

	proc := &types.Service{ID: "w", Name: "w", Namespace: "prod", Runtime: types.RuntimeTypeProcess, NetworkPolicy: pol}
	out := policy.Compile(proc).Explain()
	if got := egressUnenforcedReason(proc, out); got == "" {
		t.Fatal("process runtime with egress rules must be reported as unenforced")
	}

	ctr := &types.Service{ID: "w", Name: "w", Namespace: "prod", Runtime: types.RuntimeTypeContainer, NetworkPolicy: pol}
	if got := egressUnenforcedReason(ctr, policy.Compile(ctr).Explain()); got != "" {
		t.Fatalf("container runtime is enforced; got %q", got)
	}

	// No egress rules at all: nothing to warn about, whatever the runtime.
	bare := &types.Service{ID: "w", Name: "w", Namespace: "prod", Runtime: types.RuntimeTypeProcess}
	if got := egressUnenforcedReason(bare, policy.Compile(bare).Explain()); got != "" {
		t.Fatalf("no egress rules means no warning; got %q", got)
	}
}

func TestNetpolicyOutput_ShowsNamesNotIDs(t *testing.T) {
	const id = "5ea62148-9e5c-43f2-ad37-e107a8bb3357"
	pol := &types.ServiceNetworkPolicy{Ingress: []types.IngressRule{{From: []types.NetworkPolicyPeer{{Service: "web"}}}}}
	withPolicy := &types.Service{ID: id, Name: "api", Namespace: "nq", NetworkPolicy: pol}
	open := &types.Service{ID: id, Name: "api", Namespace: "nq"}
	for name, print := range map[string]func(){
		"policy":    func() { _ = printExplain(withPolicy, policy.Compile(withPolicy).Explain()) },
		"no policy": func() { _ = printExplain(open, policy.Compile(open).Explain()) },
		"table":     func() { _ = printNetpolicyTable([]*types.Service{withPolicy}) },
	} {
		got := captureStdout(t, print)
		if strings.Contains(got, id) || !strings.Contains(got, "api") {
			t.Errorf("%s: want the name, not the ID:\n%s", name, got)
		}
	}
	got := captureStdout(t, func() { _ = printExplain(withPolicy, policy.Compile(withPolicy).Explain()) })
	if !strings.Contains(got, "service: nq/api\npolicy:  nq/api\n") {
		t.Errorf("header:\n%s", got)
	}
	if out := explainService(open); !out.Open || out.Service != "api" || out.Namespace != "nq" || out.ServiceID != id {
		t.Errorf("open service: %+v", out)
	}
}
