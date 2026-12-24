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
	service := &types.Service{ID: "4829", Image: "postgres:16", StatusMessage: "hunter2-value",
		Instances: []types.Instance{{StatusMessage: "hunter2-value"}}, Metadata: &types.ServiceMetadata{Generation: 5173}}
	hide := func(msg string, secrets ...string) string {
		return hideSecrets(errors.New(msg), secrets, service).Error()
	}

	assert.Equal(t, "bad *** here", hide("bad hunter2-value here", "hunter2-value"), "what it said before doesn't count")
	assert.Equal(t, "DB_USER=postgres", hide("DB_USER=postgres", "postgres"), "in the image too")
	assert.Equal(t, "A=*** B=***", hide("A=4829 B=5173", "4829", "5173"), "in an ID or a counter by chance")
	assert.NoError(t, hideSecrets(nil, []string{"hunter2-value"}, service))
}

// The status shows a reason that is derived from words in the message.
func TestHideSecrets_KeepsTheReason(t *testing.T) {
	const msg = `exec: "hunter2-value": executable file not found in $PATH`
	hidden := hideSecrets(errors.New(msg), []string{"hunter2-value"}, &types.Service{}).Error()
	require.NotEqual(t, msg, hidden)
	assert.Equal(t, types.DeriveServiceReason(types.InstanceStatusFailed, msg), types.DeriveServiceReason(types.InstanceStatusFailed, hidden))
}

// A word of the message that happens to be a secret too.
func TestHideSecrets_KeepsWordsTheReasonNeeds(t *testing.T) {
	for _, c := range []struct{ msg, secret, hidden string }{
		{"cannot schedule: PW=schedule", "schedule", "cannot schedule: PW=***"},
		{"image i: Unauthorized", "Unauthorized", "image i: Unauthorized"},
		{"configmap c not found", "configmap", "configmap c not found"},
		// These only contain such a phrase, so they are hidden like any other.
		{"bad my-unauthorized-pw", "my-unauthorized-pw", "bad ***"},
		{"bad probe-hunter2", "probe-hunter2", "bad ***"},
	} {
		hidden := hideSecrets(errors.New(c.msg), []string{c.secret}, &types.Service{}).Error()
		assert.Equal(t, c.hidden, hidden)
		if strings.Contains(c.hidden, c.secret) {
			assert.Equal(t, types.DeriveServiceReason(types.InstanceStatusFailed, c.msg), types.DeriveServiceReason(types.InstanceStatusFailed, hidden))
		}
	}
}

// A retry resolves and starts anew, and its error replaces the first one.
func TestRetryCreateInstance_HidesSecretsInErrors(t *testing.T) {
	ctx, testStore, _, controller := setupTestController(t)
	require.NoError(t, repos.NewSecretRepo(testStore).CreateRef(ctx, types.FormatRef(types.ResourceTypeSecret, "default", "s"),
		&types.Secret{ID: "s", Name: "s", Namespace: "default", Data: map[string]string{"pw": "hunter2-value"}}))
	mgr := manager.NewTestRunnerManager(nil)
	mgr.SetDockerRunner(&quotingRunner{TestRunner: runner.NewTestRunner(), failAt: "create"})
	controller.runnerManager = mgr
	service := &types.Service{ID: "web", Name: "web", Namespace: "default", Image: "i", Runtime: "container",
		Env: map[string]string{"PW": "{{secret:s/pw}}"}}

	_, err := controller.CreateInstance(ctx, service, "web-0", 0)
	require.Error(t, err)
	rec := storedOnly(ctx, t, testStore)
	rec.StatusMessage = ""
	err = controller.RetryCreateInstance(ctx, service, &rec)
	require.ErrorIs(t, err, errQuoting)
	for _, text := range []string{err.Error(), storedOnly(ctx, t, testStore).StatusMessage} {
		assert.Contains(t, text, "PW=***")
		assert.NotContains(t, text, "hunter2")
	}
}

// Short, or a word of the message, a secret inside a longer value isn't
// recognized, so the whole value is hidden.
func TestResolveEnvVars_HidesAValueWithAShortSecret(t *testing.T) {
	ctx, testStore, _, controller := setupTestController(t)
	require.NoError(t, repos.NewSecretRepo(testStore).CreateRef(ctx, types.FormatRef(types.ResourceTypeSecret, "default", "s"),
		&types.Secret{ID: "s", Name: "s", Namespace: "default", Data: map[string]string{
			"short": "abc123", "newline": "abc456\n\n\n", "word": "schedule", "long": "hunter2-long"}}))
	for ref, want := range map[string]string{
		"short": "bad URL=***", "newline": "bad URL=***", "word": "bad URL=***",
		"long": "bad URL=db://u:***@h/db",
	} {
		service := &types.Service{Name: "web", Namespace: "default", Env: map[string]string{"URL": "db://u:{{secret:s/" + ref + "}}@h/db"}}
		env, secrets, err := controller.env.resolveEnvVars(ctx, service, &types.Instance{ID: "i"})
		require.NoError(t, err)
		assert.Equal(t, want, hideSecrets(errors.New("bad URL="+env["URL"]), secrets, service).Error(), ref)
	}
}
