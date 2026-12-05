package releasectl

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validPayload() *types.Service {
	return &types.Service{Name: "web", Namespace: "default", Image: "nginx:1", Scale: 1}
}

func TestValidatePayloads(t *testing.T) {
	key := svcRef("default", "web").Key()
	check := func(svc *types.Service) error {
		return ValidatePayloads(Payloads{Services: map[string]*types.Service{key: svc}})
	}

	require.NoError(t, check(validPayload()))

	noImage := validPayload()
	noImage.Image = ""
	assert.ErrorIs(t, check(noImage), ErrInvalidPayload, "an invalid spec is refused before planning")

	withProcess := validPayload()
	withProcess.Process = &types.ProcessSpec{Command: "/bin/sh", SecurityContext: &types.ProcessSecurityContext{User: "root"}}
	err := check(withProcess)
	assert.ErrorIs(t, err, ErrInvalidPayload)
	assert.ErrorIs(t, err, ErrInvalidPayload)
	assert.Contains(t, err.Error(), "not admission-checked", "the refusal says why, so it is not removed without adding the gate")

	// Server-owned values are dropped on write, so they do not fail
	// validation; the copy validated is the one that would be written.
	forged := validPayload()
	forged.Status = types.ServiceStatusRunning
	forged.Metadata = &types.ServiceMetadata{Generation: math.MaxInt64, TemplateGeneration: math.MaxInt64}
	require.NoError(t, check(forged))
	assert.Equal(t, int64(math.MaxInt64), forged.Metadata.Generation, "the payload itself is not modified")
}

// A cast that adds a reserved label is refused before anything is recorded.
// A service already stored with one can still be cast unchanged.
func TestCast_ReservedLabels(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	ref := svcRef("default", "web")
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: ref}}}
	payload := func(labels map[string]string) Payloads {
		svc := validPayload()
		svc.Labels = labels
		return Payloads{Services: map[string]*types.Service{ref.Key(): svc}}
	}

	_, _, err := c.Cast(ctx, spec, payload(map[string]string{"rune.io/role": "edge"}))
	assert.True(t, errors.Is(err, types.ErrReservedLabel), "got %v", err)
	_, statErr := c.orch.GetService(ctx, "default", "web")
	assert.Error(t, statErr, "nothing was written")

	// Stored before the rule existed.
	stamp := appStamp
	legacy := validPayload()
	legacy.ID = "web-id"
	legacy.Labels = map[string]string{"rune.io/role": "edge"}
	legacy.Metadata = &types.ServiceMetadata{OwnedBy: &stamp, CreatedAt: time.Now()}
	require.NoError(t, c.orch.CreateService(ctx, legacy))
	_, _, err = c.Cast(ctx, spec, payload(map[string]string{"rune.io/role": "edge", "team": "a"}))
	require.NoError(t, err, "an unrelated change to a service that already has the label works")
	_, _, err = c.Cast(ctx, spec, payload(map[string]string{"rune.io/role": "core"}))
	assert.True(t, errors.Is(err, types.ErrReservedLabel), "changing it is refused: %v", err)
}

// serviceFieldOwnership classifies every top-level Service field. A server
// field set on a create payload must not survive sanitizeServerFields; a
// client field must. A field added to Service fails here until classified,
// since sanitizeServerFields is a denylist that would otherwise let a new
// server-owned field through unnoticed.
var serviceFieldOwnership = map[string]bool{ // true: server-owned
	"NamespacedResource": true, "ID": true, "Status": true, "StatusReason": true, "StatusMessage": true,
	"IngressCert": true, "Instances": true, "Update": true, "Metadata": true,

	"Name": false, "Namespace": false, "Labels": false, "Image": false, "ImageRegistry": false,
	"Registry": false, "ImagePull": false, "ImagePullAnonymous": false, "Command": false, "Args": false,
	"Env": false, "EnvFrom": false, "Scale": false, "Ports": false, "Resources": false, "Health": false,
	"NetworkPolicy": false, "Expose": false, "Affinity": false, "Autoscale": false, "SecretMounts": false,
	"ConfigmapMounts": false, "Volumes": false, "InitSteps": false, "SecurityContext": false,
	"Discovery":    false, // its VIP is server-owned and checked below
	"Dependencies": false, "Runtime": false, "Process": false, "RestartPolicy": false,
	"UpdateStrategy": false, "DrainSeconds": false,
}

func TestSanitizeServerFields_CoversEveryServerOwnedField(t *testing.T) {
	typ := reflect.TypeOf(types.Service{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		serverOwned, ok := serviceFieldOwnership[f.Name]
		if !ok {
			t.Errorf("Service.%s is not classified in serviceFieldOwnership: decide whether a cast may set it", f.Name)
			continue
		}
		seen[f.Name] = true
		if !serverOwned || f.Name == "NamespacedResource" || f.Name == "Metadata" {
			continue
		}
		svc := validPayload()
		field := reflect.ValueOf(svc).Elem().Field(i)
		fillNonZero(t, field)
		sanitizeServerFields(svc)
		if f.Name == "ID" {
			assert.NotEqual(t, "forged", svc.ID, "a forged ID is replaced")
			continue
		}
		if f.Name == "Status" {
			assert.Equal(t, types.ServiceStatusPending, svc.Status)
			continue
		}
		assert.True(t, reflect.ValueOf(svc).Elem().Field(i).IsZero(), "Service.%s survives sanitizeServerFields", f.Name)
	}
	for name := range serviceFieldOwnership {
		assert.True(t, seen[name], "serviceFieldOwnership names %s, which Service no longer has", name)
	}

	// Metadata: only OwnedBy survives. Discovery: the VIP does not.
	stamp := appStamp
	svc := validPayload()
	svc.Metadata = &types.ServiceMetadata{Generation: 9, TemplateGeneration: 9, OwnedBy: &stamp, DeletionTimestamp: &time.Time{}}
	svc.Discovery = &types.ServiceDiscovery{Mode: "load-balanced", VIP: "10.0.0.9"}
	sanitizeServerFields(svc)
	assert.Equal(t, &types.ServiceMetadata{OwnedBy: &stamp}, svc.Metadata)
	assert.Empty(t, svc.Discovery.VIP)
	assert.Equal(t, "load-balanced", svc.Discovery.Mode)
}

func fillNonZero(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.String:
		v.SetString("forged")
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		if v.Elem().Kind() == reflect.Struct {
			for i := 0; i < v.Elem().NumField(); i++ {
				if v.Elem().Type().Field(i).IsExported() && v.Elem().Field(i).Kind() == reflect.String {
					v.Elem().Field(i).SetString("forged")
					return
				}
			}
		}
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
	case reflect.Map:
		v.Set(reflect.MakeMap(v.Type()))
	default:
		t.Fatalf("cannot fill %s", v.Kind())
	}
}
