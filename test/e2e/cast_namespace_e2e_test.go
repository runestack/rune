//go:build e2e
// +build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runestack/rune/test/e2e/harness"
)

const namespacedApp = `volume:
  name: data
  namespace: NS
  size: 1Gi
  storageClassName: local
  accessMode: ReadWriteOnce
secret:
  name: creds
  namespace: NS
  data: {k: v}
service:
  name: db
  namespace: NS
  image: nginx:alpine
  scale: 0
---
service:
  name: api
  image: nginx:alpine
  scale: 0
  dependencies:
    - service: db
      namespace: NS
`

func inNamespace(ns string) string { return strings.ReplaceAll(namespacedApp, "NS", ns) }

func TestCastNamespace(t *testing.T) {
	ctx := harness.New(t)
	cli := ctx.CLI
	lives := func(t *testing.T, kind, name, ns string, want bool) {
		t.Helper()
		res := cli.Run(t, "get", kind, name, "-n", ns)
		if got := res.Succeeded() && res.StdoutContains(name); got != want {
			t.Errorf("%s %s in %s: got %v, want %v\n%s", kind, name, ns, got, want, res)
		}
	}
	refused := func(t *testing.T, want string, args ...string) {
		t.Helper()
		res := cli.Run(t, args...)
		if res.Succeeded() || !res.Contains(want) {
			t.Errorf("%v: want it refused, saying %q\n%s", args, want, res)
		}
	}

	t.Run("loose files", func(t *testing.T) {
		app := []string{"cast", writeManifest(t, inNamespace("prod")), "--release", "app"}
		refused(t, "service db is in prod", append(app, "-n", "staging")...)
		lives(t, "service", "db", "staging", false)

		cli.MustRun(t, app...)
		for kind, name := range map[string]string{"volume": "data", "secret": "creds", "service": "db"} {
			lives(t, kind, name, "prod", true)
			lives(t, kind, name, "default", false)
		}
		lives(t, "service", "api", "default", true)
		cli.MustRun(t, app...)

		moved := []string{"cast", writeManifest(t, inNamespace("live")), "--release", "app", "--yes"}
		refused(t, "volume data: prod → live", append(moved, "--dry-run")...)
		refused(t, "volume data: prod → live", moved...)
		lives(t, "volume", "data", "prod", true)
		lives(t, "volume", "data", "live", false)
		cli.MustRun(t, append(moved, "--move")...)
		lives(t, "service", "db", "live", true)
		lives(t, "service", "db", "prod", false)
	})

	t.Run("runeset", func(t *testing.T) {
		dir := t.TempDir()
		pack := func(manifestNS, castNS string) string {
			body := "service:\n  name: web\n" + castNS + "  image: nginx:alpine\n  scale: 0\n"
			return namespacePackage(t, filepath.Join(dir, "web.runeset.tgz"), "name: web\nversion: 0.1.0\n"+manifestNS, body)
		}
		// As a version that ignored runeset.yaml left it.
		cli.MustRun(t, "cast", pack("", ""))
		withNS := pack("namespace: demo\n", "")
		refused(t, "already in default", "cast", withNS)
		lives(t, "service", "web", "demo", false)
		cli.MustRun(t, "cast", withNS, "-n", "default")
		cli.MustRun(t, "release", "uninstall", "web", "--yes")
		cli.MustRun(t, "cast", withNS)
		lives(t, "service", "web", "demo", true)
		lives(t, "service", "web", "default", false)
	})

	t.Run("rollback", func(t *testing.T) {
		dir := t.TempDir()
		pack := func(file, manifestNS, ns, ver string) string {
			body := "service:\n  name: multi\n  namespace: " + ns + "\n  image: nginx:alpine\n  scale: 0\n  env: {VERSION: \"" + ver + "\"}\n"
			return namespacePackage(t, filepath.Join(dir, file+".runeset.tgz"), "name: multi\nversion: 0.1.0\nnamespace: "+manifestNS+"\n", body)
		}
		cli.MustRun(t, "cast", pack("one", "home", "away", "one"))
		cli.MustRun(t, "cast", pack("two", "home", "away", "two"))
		cli.MustRun(t, "release", "rollback", "multi", "-n", "home")
		if res := cli.MustRun(t, "get", "service", "multi", "-n", "away", "-o", "yaml"); !res.StdoutContains("VERSION: one") {
			t.Errorf("not rolled back:\n%s", res)
		}
		cli.MustRun(t, "cast", pack("three", "home", "afar", "three"), "--yes", "--move")
		refused(t, "service multi: afar → away", "release", "rollback", "multi", "-n", "home", "--yes")
		lives(t, "service", "multi", "afar", true)
	})
}

func namespacePackage(t *testing.T, path, manifest, cast string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "casts"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"runeset.yaml": manifest, "casts/app.yaml": cast} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	packRuneset(t, root, path)
	return path
}
