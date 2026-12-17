//go:build e2e
// +build e2e

package e2e

import (
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/test/e2e/harness"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Every delete that offers --ignore-not-found honours it for a missing
// resource, and fails without it. A service is tried with and without --force,
// because only the confirmation that --force skips looks it up first.
func TestDelete_IgnoreNotFoundForEveryKind(t *testing.T) {
	ctx := harness.New(t)
	for _, args := range [][]string{
		{"delete", "service", "ghost"},
		{"delete", "service", "ghost", "--force"},
		{"service", "delete", "ghost"},
		{"service", "delete", "ghost", "--force"},
		{"delete", "secret", "ghost"},
		{"delete", "configmap", "ghost"},
		{"configmap", "delete", "ghost"},
		{"delete", "volume", "ghost"},
		{"delete", "volume", "ghost", "--force"},
		{"delete", "storageclass", "ghost"},
	} {
		if r := ctx.CLI.Run(t, args...); r.Succeeded() || !r.Contains("not found") {
			t.Errorf("deleting a missing one without --ignore-not-found did not fail as not found:\n%s", r)
		}
		if r := ctx.CLI.Run(t, append(args, "--ignore-not-found")...); !r.Succeeded() || !r.Contains("not found (ignored)") {
			t.Errorf("--ignore-not-found failed:\n%s", r)
		}
	}
}

func createSecret(t *testing.T, ctx *harness.Context, name string) generated.SecretServiceClient {
	t.Helper()
	secrets := generated.NewSecretServiceClient(ctx.Conn())
	c, cancel := ctx.Ctx()
	defer cancel()
	if _, err := secrets.CreateSecret(c, &generated.CreateSecretRequest{Secret: &generated.Secret{
		Name: name, Namespace: "default", Type: "static", Data: map[string]string{"k": "v"},
	}}); err != nil {
		t.Fatalf("create secret %s: %v", name, err)
	}
	return secrets
}

func secretExists(t *testing.T, ctx *harness.Context, secrets generated.SecretServiceClient, name string) bool {
	t.Helper()
	c, cancel := ctx.Ctx()
	defer cancel()
	_, err := secrets.GetSecret(c, &generated.GetSecretRequest{Name: name, Namespace: "default"})
	if status.Code(err) == codes.NotFound {
		return false
	}
	if err != nil {
		t.Fatalf("get secret %s: %v", name, err)
	}
	return true
}

// The `rune delete <name>` shorthand tries each kind in turn. With
// --ignore-not-found it still finds a secret past the missing service, and
// passes only when no kind has the name.
func TestDelete_ShorthandIgnoreNotFoundStillFindsTheResource(t *testing.T) {
	ctx := harness.New(t)
	secrets := createSecret(t, ctx, "shorty")

	ctx.CLI.MustRun(t, "delete", "shorty", "--force", "--ignore-not-found")
	if secretExists(t, ctx, secrets, "shorty") {
		t.Fatal("the shorthand with --ignore-not-found stopped at the missing service and left the secret")
	}

	if r := ctx.CLI.Run(t, "delete", "ghost", "--force"); r.Succeeded() {
		t.Errorf("deleting a name no kind has succeeded:\n%s", r)
	}
	ctx.CLI.MustRun(t, "delete", "ghost", "--force", "--ignore-not-found")
}

// Only a service delete has a dry run, so the shorthand's dry run must not
// go on to delete another kind by that name.
func TestDelete_ShorthandDryRunDeletesNothing(t *testing.T) {
	ctx := harness.New(t)
	secrets := createSecret(t, ctx, "dry")

	if r := ctx.CLI.Run(t, "delete", "dry", "--dry-run"); r.Succeeded() {
		t.Errorf("a dry run for a name that is not a service succeeded:\n%s", r)
	}
	ctx.CLI.MustRun(t, "delete", "dry", "--dry-run", "--ignore-not-found")
	if !secretExists(t, ctx, secrets, "dry") {
		t.Fatal("a dry run deleted the secret")
	}
}

// A prompt reads one line. The rest of a piped-in script, or the answer to the
// next question, is not its to take.
func TestDelete_LeavesTheRestOfStdin(t *testing.T) {
	ctx := harness.New(t)
	for _, name := range []string{"one", "two"} {
		ctx.CLI.MustRun(t, "cast", writeManifest(t, "service:\n  name: "+name+"\n  image: nginx:alpine\n  scale: 0\n"), "--release", name)
	}
	// The next line isn't an answer, so the script must stop here.
	r := ctx.CLI.RunScript(t, "set -e\n\"$RUNE\" delete service one\necho next\necho reached the end\n")
	if r.Succeeded() || r.StdoutContains("reached the end") || !r.Contains("nothing was deleted") {
		t.Errorf("the script went on after a delete that didn't happen:\n%s", r)
	}

	r = ctx.CLI.RunScript(t, `set -e
"$RUNE" delete service one
y
echo after the first
printf 'y\ny\n' | { "$RUNE" delete service two; "$RUNE" delete service one --ignore-not-found; read -r left; echo "left: $left"; }
`)
	if !r.Succeeded() || !r.StdoutContains("after the first") || !r.StdoutContains("left: y") {
		t.Errorf("the rest of the input was lost:\n%s", r)
	}
}
