package instance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type staleSettingsRunner struct{ *runner.TestRunner }

func (staleSettingsRunner) StaleSettings(context.Context, *types.Instance) (string, error) {
	return "no DNS", nil
}

func TestClassifyInstance_StaleSettings(t *testing.T) {
	ctx := context.Background()
	mounted := &fakeMountResolver{targets: map[string]string{"default/data-db-0": "/mnt/x"}}
	for _, tc := range []struct {
		name     string
		template int64
		runner   types.InstanceStatus
		volumes  bool
		mounts   *fakeMountResolver
		volume   types.VolumeStatus
		restart  types.RestartPolicy
		unbound  bool // the instance's record names no volumes
		want     CompatClass
	}{
		{name: "running", runner: types.InstanceStatusRunning, want: CompatStale},
		{name: "a template change is an update", template: 2, runner: types.InstanceStatusRunning, want: CompatOutdated},
		{name: "not running in the runner", runner: types.InstanceStatusStarting, want: CompatOK},
		{name: "its volume is mounted", runner: types.InstanceStatusRunning, volumes: true, mounts: mounted, want: CompatStale},
		{name: "its volume is not mounted yet", runner: types.InstanceStatusRunning, volumes: true,
			mounts: &fakeMountResolver{}, want: CompatOK},
		{name: "its volume could not be mounted again", runner: types.InstanceStatusRunning, volumes: true, mounts: mounted,
			volume: types.VolumeStatusFailed, want: CompatOK},
		{name: "its volume is gone", runner: types.InstanceStatusRunning, volumes: true, mounts: mounted,
			volume: "gone", want: CompatOK},
		{name: "which volume it uses was not recorded", runner: types.InstanceStatusRunning, volumes: true, mounts: mounted,
			unbound: true, want: CompatOK},
		{name: "only an operator may restart it", runner: types.InstanceStatusRunning, restart: types.RestartPolicyNever, want: CompatOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := store.NewTestStore()
			tr := runner.NewTestRunner()
			mgr := manager.NewTestRunnerManager(nil)
			mgr.SetDockerRunner(staleSettingsRunner{tr})
			c := NewController(st, mgr, log.NewTestLogger())
			if tc.mounts != nil {
				c.SetMountResolver(tc.mounts)
			}
			svc := &types.Service{ID: "db", Name: "db", Namespace: "default", Scale: 1, Runtime: types.RuntimeTypeContainer,
				RestartPolicy: tc.restart, Metadata: &types.ServiceMetadata{TemplateGeneration: max(tc.template, 1)}}
			if tc.volumes {
				svc.Volumes = []types.VolumeMount{{Name: "data", MountPath: "/data", ClaimTemplate: &types.VolumeClaimTemplate{}}}
				vol := &types.Volume{ID: "data-db-0", Name: "data-db-0", Namespace: "default", Status: types.VolumeStatusBound}
				require.Equal(t, "default/data-db-0", vol.MountKey())
				if tc.volume != "" {
					vol.Status = tc.volume
				}
				if tc.volume != "gone" {
					require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", vol.Name, vol))
				}
			}
			inst := &types.Instance{ID: "db-0", Name: "db-0", Namespace: "default", ServiceID: "db", ServiceName: "db",
				Runner: types.RunnerTypeDocker, Status: types.InstanceStatusRunning, ContainerID: "c",
				Metadata: &types.InstanceMetadata{ServiceGeneration: 1}}
			if tc.volumes && !tc.unbound {
				inst.Metadata.VolumeMounts = []types.ResolvedVolumeMount{{Name: "data", VolumeName: "data-db-0", VolumeNamespace: "default"}}
			}
			tr.StatusResults[inst.ID] = tc.runner
			assert.Equal(t, tc.want, c.ClassifyInstance(ctx, inst, svc).Class)
		})
	}
}

type stuckRunner struct {
	*runner.TestRunner
	stop, remove error
}

func (r stuckRunner) Stop(context.Context, *types.Instance, time.Duration) error { return r.stop }
func (r stuckRunner) Remove(context.Context, *types.Instance, bool) error        { return r.remove }

// The container is certainly gone or stopped unless both calls failed.
func TestTryDeleteInstance(t *testing.T) {
	ctx, busy := context.Background(), errors.New("daemon busy")
	for name, tc := range map[string]struct {
		stop, remove error
		want         types.InstanceStatus
	}{
		"removed":          {nil, nil, types.InstanceStatusDeleted},
		"only stopped":     {nil, busy, types.InstanceStatusDeleted},
		"removed by force": {busy, nil, types.InstanceStatusDeleted},
		"neither":          {busy, busy, types.InstanceStatusRunning},
	} {
		t.Run(name, func(t *testing.T) {
			st := store.NewTestStore()
			mgr := manager.NewTestRunnerManager(nil)
			mgr.SetDockerRunner(stuckRunner{runner.NewTestRunner(), tc.stop, tc.remove})
			c := NewController(st, mgr, log.NewTestLogger())
			inst := &types.Instance{ID: "db-0", Name: "db-0", Namespace: "default", ServiceName: "db",
				Runner: types.RunnerTypeDocker, Status: types.InstanceStatusRunning, StatusMessage: "ok", ContainerID: "c"}
			require.NoError(t, st.Create(ctx, types.ResourceTypeInstance, "default", inst.ID, inst))

			err := c.TryDeleteInstance(ctx, inst)
			assert.Equal(t, tc.stop != nil || tc.remove != nil, err != nil)
			assert.Equal(t, tc.want == types.InstanceStatusRunning, errors.Is(err, ErrInstanceKept))
			got, getErr := st.GetInstanceByID(ctx, "default", "db-0")
			require.NoError(t, getErr)
			assert.Equal(t, tc.want, got.Status)
			if tc.want == types.InstanceStatusRunning {
				assert.Equal(t, "ok", got.StatusMessage)
			}
		})
	}
}
