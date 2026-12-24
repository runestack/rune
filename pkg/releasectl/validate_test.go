package releasectl

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/authctx"
	"github.com/runestack/rune/pkg/authz"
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
		return ValidatePayloads(Payloads{Services: map[string]*types.Service{key: svc}}, false)
	}

	require.NoError(t, check(validPayload()))

	noImage := validPayload()
	noImage.Image = ""
	assert.ErrorIs(t, check(noImage), ErrInvalidPayload, "an invalid spec is refused before planning")

	noEnvName := validPayload()
	noEnvName.Env = map[string]string{"": "x"}
	assert.ErrorIs(t, check(noEnvName), ErrInvalidPayload)
	assert.NoError(t, ValidatePayloads(Payloads{Services: map[string]*types.Service{key: noEnvName}}, true), "a rollback")
	assert.ErrorIs(t, ValidatePayloads(Payloads{Services: map[string]*types.Service{key: noImage}}, true), ErrInvalidPayload)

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

// ownership of a Service field a cast payload can carry.
type ownership int

const (
	clientOwned ownership = iota // persisted from the payload
	serverOwned                  // never persisted from a payload
	refused                      // a payload carrying it is refused outright
)

// serviceFieldOwnership classifies every top-level Service field. A field
// added to Service fails the test below until it is classified here, since
// sanitizeServerFields and carryServerState both list server fields by name
// and would otherwise let a new one through unnoticed.
var serviceFieldOwnership = map[string]ownership{
	"NamespacedResource": serverOwned, "ID": serverOwned, "Status": serverOwned, "StatusReason": serverOwned,
	"StatusMessage": serverOwned, "IngressCert": serverOwned, "Instances": serverOwned, "Update": serverOwned,
	"Metadata": serverOwned, "ExposeUnserved": serverOwned,

	"Process": refused,

	"Name": clientOwned, "Namespace": clientOwned, "Labels": clientOwned, "Image": clientOwned,
	"ImageRegistry": clientOwned, "Registry": clientOwned, "ImagePull": clientOwned,
	"ImagePullAnonymous": clientOwned, "Command": clientOwned, "Args": clientOwned, "Env": clientOwned,
	"EnvFrom": clientOwned, "Scale": clientOwned, "Ports": clientOwned, "Resources": clientOwned,
	"Health": clientOwned, "NetworkPolicy": clientOwned, "Expose": clientOwned, "Affinity": clientOwned,
	"Autoscale": clientOwned, "SecretMounts": clientOwned, "ConfigmapMounts": clientOwned,
	"Volumes": clientOwned, "InitSteps": clientOwned, "SecurityContext": clientOwned,
	"Discovery":    clientOwned, // its VIP is server-owned and checked below
	"Dependencies": clientOwned, "Runtime": clientOwned, "RestartPolicy": clientOwned,
	"UpdateStrategy": clientOwned, "DrainSeconds": clientOwned,
}

// On both the create path (sanitizeServerFields) and the update path
// (carryServerState), a server-owned field a payload sets is not what gets
// written, and a client-owned one is.
func TestServerOwnedFieldsDoNotPersistFromAPayload(t *testing.T) {
	typ := reflect.TypeOf(types.Service{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		class, ok := serviceFieldOwnership[f.Name]
		if !ok {
			t.Errorf("Service.%s is not classified in serviceFieldOwnership: decide whether a cast may set it", f.Name)
			continue
		}
		seen[f.Name] = true
		switch {
		case f.Name == "NamespacedResource" || class == refused:
			continue
		case f.Name == "Metadata":
			continue // checked below: only OwnedBy survives
		}

		forged := validPayload()
		fillNonZero(t, reflect.ValueOf(forged).Elem().Field(i))
		value := reflect.ValueOf(forged).Elem().Field(i).Interface()

		created := deepCopy(forged)
		sanitizeServerFields(created)
		stored := validPayload()
		stored.ID = "stored-id"
		stored.Metadata = &types.ServiceMetadata{Generation: 1, TemplateGeneration: 1}
		updated := deepCopy(forged)
		require.NoError(t, carryServerState(stored, updated))
		// A record stored before IDs were required has none to carry.
		legacy := deepCopy(stored)
		legacy.ID = ""
		overLegacy := deepCopy(forged)
		require.NoError(t, carryServerState(legacy, overLegacy))

		for path, svc := range map[string]*types.Service{"create": created, "update": updated, "update of an ID-less record": overLegacy} {
			got := reflect.ValueOf(svc).Elem().Field(i).Interface()
			if class == serverOwned {
				assert.False(t, reflect.DeepEqual(got, value), "%s: Service.%s persists from the payload", path, f.Name)
			} else {
				assert.True(t, reflect.DeepEqual(got, value), "%s: client field Service.%s was dropped", path, f.Name)
			}
		}
	}
	for name := range serviceFieldOwnership {
		assert.True(t, seen[name], "serviceFieldOwnership names %s, which Service no longer has", name)
	}

	// Metadata: only OwnedBy survives a create. Discovery: the VIP does not.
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
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(v.Int() + 3)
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
		m := reflect.MakeMap(v.Type())
		elem := reflect.New(v.Type().Elem()).Elem()
		if elem.Kind() == reflect.String {
			elem.SetString("forged")
		}
		m.SetMapIndex(reflect.ValueOf("forged").Convert(v.Type().Key()), elem)
		v.Set(m)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fillNonZero(t, v.Field(i))
				return
			}
		}
		t.Fatalf("cannot fill %s: no exported fields", v.Type())
	default:
		t.Fatalf("cannot fill %s", v.Kind())
	}
}

// A volume payload the CreateVolume checks refuse fails the cast before
// anything is recorded. Those checks run after the verb checks, so a caller
// denied there learns nothing about storage classes or the hostPath
// allowlist.
func TestCast_VolumeChecksRunAfterAdmission(t *testing.T) {
	c, _ := newTestController(t)
	ctx := context.Background()
	vol := types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: "default", Name: "data"}
	spec := release.ReleaseSpec{Name: "app", Namespace: "default", Resources: []release.DesiredResource{{Ref: vol}}}
	payload := Payloads{Volumes: map[string]*types.Volume{vol.Key(): {Name: "data", Namespace: "default", StorageClassName: "local-host"}}}
	called := 0
	c.SetVolumeValidator(func(context.Context, *types.Volume) error {
		called++
		return errors.New("hostPath outside the allowlist")
	})

	_, _, err := c.Cast(ctx, spec, payload)
	assert.ErrorIs(t, err, ErrInvalidPayload)
	assert.Contains(t, err.Error(), "hostPath outside the allowlist")
	_, found, gerr := (&records{repo: c.releases}).Get(ctx, "default", "app")
	require.NoError(t, gerr)
	assert.False(t, found, "nothing was recorded")

	called = 0
	c.SetAdmission(authz.NewGate(noVolumes{}))
	_, _, err = c.Cast(authctx.WithSubject(ctx, "ci"), spec, payload)
	assert.True(t, authz.IsDenied(err), "got %v", err)
	assert.Zero(t, called, "a denied caller never reaches the volume checks")
}
