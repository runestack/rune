//go:build e2e
// +build e2e

package e2e

import (
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/test/e2e/harness"
)

// A service at scale 0 never becomes Running, so a release must not wait for
// that. With --atomic, waiting ended in rolling back a healthy release.
func TestRelease_ScaleZeroFinishes(t *testing.T) {
	harness.RequireDocker(t)
	ctx := harness.New(t)

	ctx.CLI.MustRun(t, "cast", writeManifest(t, `
services:
  - name: web
    image: nginx:alpine
    scale: 1
  - name: idle
    image: nginx:alpine
    scale: 0
`), "--yes", "--atomic", "--release", "app")

	// Scaling a running service to 0 waits for its last instance to go.
	ctx.CLI.MustRun(t, "cast", writeManifest(t, `
services:
  - name: web
    image: nginx:alpine
    scale: 0
  - name: idle
    image: nginx:alpine
    scale: 0
`), "--yes", "--atomic", "--release", "app")

	c, cancel := ctx.Ctx()
	defer cancel()
	for _, name := range []string{"web", "idle"} {
		res, err := generated.NewServiceServiceClient(ctx.Conn()).GetService(c, &generated.GetServiceRequest{
			Name: name, Namespace: "default",
		})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Service.Scale != 0 {
			t.Fatalf("%s: scale %d after casting it to 0", name, res.Service.Scale)
		}
	}
	insts, err := generated.NewInstanceServiceClient(ctx.Conn()).ListInstances(c, &generated.ListInstancesRequest{Namespace: "default"})
	if err != nil {
		t.Fatalf("list instances: %v", err)
	}
	for _, inst := range insts.Instances {
		if inst.Status == generated.InstanceStatus_INSTANCE_STATUS_RUNNING {
			t.Fatalf("instance %s is still running after the cast finished", inst.Name)
		}
	}
}
