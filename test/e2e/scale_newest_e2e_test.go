//go:build e2e
// +build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/test/e2e/harness"
)

// The newest scale request wins, also while an earlier one is still under way.

func scaleOver(t *testing.T, ctx *harness.Context, svc generated.ServiceServiceClient, req *generated.ScaleServiceRequest) {
	t.Helper()
	c, cancel := ctx.Ctx()
	defer cancel()
	req.Namespace = "default"
	if _, err := svc.ScaleService(c, req); err != nil {
		t.Fatalf("scale %s to %d: %v", req.Name, req.Scale, err)
	}
}

// While a gradual scale to 0 is part way, a request for the scale it stands at
// is where the service stays.
func TestScale_ARequestDuringAGradualOneWins(t *testing.T) {
	ctx := harness.New(t)
	svc := generated.NewServiceServiceClient(ctx.Conn())
	castScaledService(t, ctx, &svc, "web", 4)

	scaleOver(t, ctx, svc, &generated.ScaleServiceRequest{Name: "web", Scale: 0,
		Mode: generated.ScalingMode_SCALING_MODE_GRADUAL, StepSize: 1, IntervalSeconds: 2})
	var at int
	ctx.Eventually(harness.DefaultConvergeTimeout, "the gradual scale to be part way", func() bool {
		s, err := getScale(ctx, &svc, "web")
		at = s
		return err == nil && s > 0 && s < 4
	})
	scaleOver(t, ctx, svc, &generated.ScaleServiceRequest{Name: "web", Scale: int32(at),
		Mode: generated.ScalingMode_SCALING_MODE_IMMEDIATE})

	for until := time.Now().Add(6 * time.Second); time.Now().Before(until); time.Sleep(200 * time.Millisecond) {
		if s, err := getScale(ctx, &svc, "web"); err == nil && s != at {
			t.Fatalf("scale moved to %d after a request for %d", s, at)
		}
	}
}

// A waiting `rune scale` hears that a later request replaced it.
func TestScale_TheWaitingCLIHearsItWasSuperseded(t *testing.T) {
	ctx := harness.New(t)
	svc := generated.NewServiceServiceClient(ctx.Conn())
	castScaledService(t, ctx, &svc, "api", 3)

	done := make(chan harness.Result, 1)
	go func() { done <- ctx.CLI.Run(t, "scale", "api", "0", "--mode", "gradual", "--interval", "2s") }()
	ctx.Eventually(harness.DefaultConvergeTimeout, "the gradual scale to start", func() bool {
		s, err := getScale(ctx, &svc, "api")
		return err == nil && s < 3
	})
	scaleOver(t, ctx, svc, &generated.ScaleServiceRequest{Name: "api", Scale: 2,
		Mode: generated.ScalingMode_SCALING_MODE_IMMEDIATE})

	requireStopped(t, done, "scaling api to 0 stopped: superseded by a later request to scale to 2")
}

// A waiting `rune stop` hears that a restart brought the service back.
func TestStop_TheWaitingCLIHearsOfARestart(t *testing.T) {
	ctx := harness.New(t)
	svc := generated.NewServiceServiceClient(ctx.Conn())
	inst := generated.NewInstanceServiceClient(ctx.Conn())
	// PID 1 ignores SIGTERM, so the stop takes until the runtime kills it.
	file := filepath.Join(t.TempDir(), "slow.yaml")
	body := "service:\n  name: slow\n  image: alpine:latest\n  imagePull: missing\n  scale: 1\n  command: sleep\n  args: [\"3600\"]\n"
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatalf("write service file: %v", err)
	}
	ctx.CLI.MustRun(t, "cast", file, "--detach", "--release", "slow")
	ctx.Eventually(harness.DefaultConvergeTimeout, "a live instance", func() bool {
		return len(liveInstanceIDs(ctx, inst, "slow")) == 1
	})

	done := make(chan harness.Result, 1)
	go func() { done <- ctx.CLI.Run(t, "stop", "slow") }()
	ctx.Eventually(harness.DefaultConvergeTimeout, "the stop to be applied", func() bool {
		s, err := getScale(ctx, &svc, "slow")
		return err == nil && s == 0
	})
	ctx.CLI.MustRun(t, "restart", "slow", "--detach")

	requireStopped(t, done, "scaling slow to 0 stopped: the scale was changed to 1 by another request")
}

func requireStopped(t *testing.T, done <-chan harness.Result, want string) {
	t.Helper()
	select {
	case res := <-done:
		if res.Succeeded() || !strings.Contains(res.Stdout+res.Stderr, want) {
			t.Fatalf("want a failure saying %q, got: %s", want, res)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the CLI kept waiting after its request was replaced")
	}
}
