package instance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// quotingRunner fails at one step, and its error repeats what it was given.
type quotingRunner struct {
	*runner.TestRunner
	failAt string
	before func()
}

var errQuoting = errors.New("refused")

func quoteAll(instance *types.Instance) error {
	var all []string
	for k, v := range instance.Environment {
		all = append(all, k+"="+v, fmt.Sprintf("%q", v))
	}
	for _, m := range instance.Metadata.SecretMounts {
		for _, v := range m.Data {
			all = append(all, v)
		}
	}
	return fmt.Errorf("%w: %s", errQuoting, strings.Join(all, " "))
}

func (r *quotingRunner) Create(_ context.Context, instance *types.Instance) error {
	if r.before != nil {
		r.before()
	}
	if r.failAt == "create" {
		return quoteAll(instance)
	}
	return nil
}

func (r *quotingRunner) Start(_ context.Context, instance *types.Instance) error {
	return quoteAll(instance)
}

func (r *quotingRunner) RunInit(_ context.Context, instance *types.Instance, _ types.InitStep) (int, error) {
	if r.failAt == "init" {
		return 0, quoteAll(instance)
	}
	return 0, nil
}

func TestCreateInstance_HidesSecretsInErrors(t *testing.T) {
	for _, failAt := range []string{"init", "create", "start"} {
		t.Run(failAt, func(t *testing.T) {
			ctx, testStore, _, controller := setupTestController(t)
			r := &quotingRunner{TestRunner: runner.NewTestRunner(), failAt: failAt}
			mgr := manager.NewTestRunnerManager(nil)
			mgr.SetDockerRunner(r)
			controller.runnerManager = mgr

			secrets := repos.NewSecretRepo(testStore)
			for name, data := range map[string]map[string]string{
				"ref":     {"pw": "hunter2-ref"},
				"all":     {"PW": "hunter2-all", "LINES": "hunter2-a\nhunter2-b\n"},
				"mounted": {"pw": "hunter2-mounted"},
				"byname":  {"pw": "hunter2-byname"},
				"other":   {"pw": "hunter2-ref-and-more", "user": "postgres", "pin": "482913", "unused": "visible"},
			} {
				require.NoError(t, secrets.CreateRef(ctx, types.FormatRef(types.ResourceTypeSecret, "default", name),
					&types.Secret{ID: name, Name: name, Namespace: "default", Data: data}))
			}
			require.NoError(t, repos.NewConfigRepo(testStore).Create(ctx, types.FormatRef(types.ResourceTypeConfigmap, "default", "conf"),
				&types.Configmap{ID: "conf", Name: "conf", Namespace: "default", Data: map[string]string{"level": "verbose-logs"}}))
			service := &types.Service{
				ID: "web", Name: "web", Namespace: "default", Image: "postgres:16", Runtime: "container",
				StatusMessage: "failed before with hunter2-ref",
				Env: map[string]string{
					"URL":   "db://u:{{ secret:ref/pw }}@{{secret:other.default.rune/pw}}",
					"PLAIN": "visible", "CONF": "{{configmap:conf/level}}", "DB_USER": "{{secret:other/user}}", "PIN": "{{secret:other/pin}}",
				},
				EnvFrom:      []types.EnvFromSource{{SecretName: "all", Namespace: "default"}},
				SecretMounts: []types.SecretMount{{Name: "m", MountPath: "/m", SecretName: "mounted"}, {Name: "byname", MountPath: "/n"}},
				InitSteps: []types.InitStep{{Name: "prepare", Image: "i", Command: "true",
					RunIf: types.RunIf{Type: types.RunIfAlways}, RestartPolicy: types.InitStepRestartNever}},
			}

			_, err := controller.CreateInstance(ctx, service, "web-0", 0)
			require.ErrorIs(t, err, errQuoting)
			rec := storedOnly(ctx, t, testStore)
			texts := map[string]string{"returned": err.Error(), "status": rec.StatusMessage}
			if failAt == "init" {
				texts["init step"] = rec.InitStates[0].Message
			}
			for where, text := range texts {
				assert.NotContains(t, text, "hunter2", where)
				assert.Contains(t, text, "db://u:***@***", where)
				assert.NotContains(t, text, "482913", where)
				assert.Contains(t, text, "PLAIN=visible", where)
				assert.Contains(t, text, "CONF=verbose-logs", where)
				// In the image too, so hiding it would only give it away.
				assert.Contains(t, text, "DB_USER=postgres", where)
			}
		})
	}
}

// A read of its own could fail, or find the next value of a rotated secret.
func TestCreateInstance_HidesWhatItResolved(t *testing.T) {
	ctx, testStore, _, controller := setupTestController(t)
	secrets := repos.NewSecretRepo(testStore)
	require.NoError(t, secrets.CreateRef(ctx, types.FormatRef(types.ResourceTypeSecret, "default", "s"),
		&types.Secret{ID: "s", Name: "s", Namespace: "default", Data: map[string]string{"pw": "hunter2-old"}}))
	r := &quotingRunner{TestRunner: runner.NewTestRunner(), failAt: "create", before: func() {
		require.NoError(t, secrets.Delete(ctx, "default", "s"))
	}}
	mgr := manager.NewTestRunnerManager(nil)
	mgr.SetDockerRunner(r)
	controller.runnerManager = mgr

	_, err := controller.CreateInstance(ctx, &types.Service{ID: "web", Name: "web", Namespace: "default", Image: "i",
		Runtime: "container", Env: map[string]string{"PW": "{{secret:s/pw}}"}}, "web-0", 0)
	require.ErrorIs(t, err, errQuoting)
	assert.Contains(t, storedOnly(ctx, t, testStore).StatusMessage, "PW=***")
}

func TestHideSecrets(t *testing.T) {
	service := &types.Service{Image: "postgres:16", StatusMessage: "hunter2-value", Instances: []types.Instance{{StatusMessage: "hunter2-value"}}}
	hide := func(msg string, secrets ...string) string {
		return hideSecrets(errors.New(msg), secrets, service).Error()
	}

	assert.Equal(t, "bad *** here", hide("bad hunter2-value here", "hunter2-value"), "what it said before doesn't count")
	assert.Equal(t, "*** and ***", hide("hunter2-ref-and-more and hunter2-ref", "hunter2-ref", "hunter2-ref-and-more"), "the longest first")
	assert.Equal(t, "line ***, all ***", hide(`line hunter2-a, all hunter2-a\nhunter2-b`, "hunter2-a\nhunter2-b\n"))
	assert.Equal(t, "DB_USER=postgres", hide("DB_USER=postgres", "postgres"), "in the image too")

	// Short ones can be words of the message.
	assert.Equal(t, `docker failed: PW=*** and "***", not docker2`, hide(`docker failed: PW=docker and "docker", not docker2`, "docker"))
	assert.Equal(t, "PW=dockerd", hide("PW=dockerd", "docker"))
	assert.Equal(t, "PW=***", hide("PW=a.b", "a.b"))
	assert.Equal(t, "PW=axb", hide("PW=axb", "a.b"))

	assert.NoError(t, hideSecrets(nil, []string{"hunter2-value"}, service))
	assert.Equal(t, errQuoting, hideSecrets(errQuoting, []string{"hunter2-value", "", " "}, service), "an unchanged error isn't wrapped")
}

// The status shows a reason that is derived from words in the message.
func TestHideSecrets_KeepsTheReason(t *testing.T) {
	const msg = `exec: "hunter2-value": executable file not found in $PATH`
	hidden := hideSecrets(errors.New(msg), []string{"hunter2-value"}, &types.Service{}).Error()
	require.NotEqual(t, msg, hidden)
	assert.Equal(t, types.DeriveServiceReason(types.InstanceStatusFailed, msg), types.DeriveServiceReason(types.InstanceStatusFailed, hidden))
}
