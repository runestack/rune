//go:build e2e
// +build e2e

package e2e

import (
	"encoding/json"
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
		back := []string{"release", "rollback", "multi", "-n", "home", "--yes"}
		refused(t, "service multi: afar → away", back...)
		lives(t, "service", "multi", "afar", true)
		cli.MustRun(t, append(back, "--move")...)
		lives(t, "service", "multi", "away", true)
	})

	// Casts that ignored the namespaces in the file, as earlier versions did.
	// Each error's advice is followed to the letter.
	asBefore := func(t *testing.T, ns string, args ...string) {
		t.Helper()
		cli.MustRun(t, append([]string{"cast", "--yes", "-n", ns, "--override-namespace"}, args...)...)
	}
	releases := func(t *testing.T, name string, want int) {
		t.Helper()
		out := cli.MustRun(t, "release", "list", "-A").Stdout
		if got := strings.Count(out, " "+name+" "); got != want {
			t.Errorf("%d releases named %s, want %d:\n%s", got, name, want, out)
		}
	}

	t.Run("upgrade with -n", func(t *testing.T) {
		app := []string{writeManifest(t, inNamespace("elsewhere")), "--release", "withflag"}
		asBefore(t, "staging", app...)
		refused(t, "To keep its resources there, add --override-namespace", append([]string{"cast", "-n", "staging"}, app...)...)
		cli.MustRun(t, append([]string{"cast", "-n", "staging", "--override-namespace"}, app...)...)
		lives(t, "volume", "data", "staging", true)
		lives(t, "volume", "data", "elsewhere", false)
		releases(t, "withflag", 1)
	})

	t.Run("upgrade without -n", func(t *testing.T) {
		app := []string{writeManifest(t, strings.ReplaceAll(inNamespace("elsewhere"), "api", "api2")), "--release", "noflag"}
		asBefore(t, "default", app...)
		want := "cast with -n default --override-namespace"
		refused(t, want, append([]string{"cast"}, app...)...)
		res := cli.MustRun(t, append([]string{"cast", "--dry-run", "-o", "json"}, app...)...)
		var out struct {
			Applyable bool
			Refused   string
		}
		if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil || out.Applyable || !strings.Contains(out.Refused, want) {
			t.Errorf("dry run as JSON: %v\n%s", err, res)
		}
		cli.MustRun(t, append([]string{"cast", "-n", "default", "--override-namespace"}, app...)...)
		releases(t, "noflag", 1)
	})

	t.Run("upgrade a runeset", func(t *testing.T) {
		dir := t.TempDir()
		pack := func(ver, ns string) string {
			return namespacePackage(t, filepath.Join(dir, ver+".runeset.tgz"), "name: old\nversion: 0.1.0\nnamespace: demo\n",
				"service:\n  name: old\n  namespace: "+ns+"\n  image: nginx:alpine\n  scale: 0\n  env: {VERSION: \""+ver+"\"}\n")
		}
		asBefore(t, "default", pack("one", "demo"))
		two := pack("two", "demo")
		refused(t, "cast with -n default --override-namespace", "cast", two)
		cli.MustRun(t, "cast", two, "-n", "default", "--override-namespace")
		releases(t, "old", 1)

		cli.MustRun(t, "cast", pack("three", "default"), "-n", "default")
		cli.MustRun(t, "release", "rollback", "old")
		if res := cli.MustRun(t, "get", "service", "old", "-o", "yaml"); !res.StdoutContains("VERSION: two") {
			t.Errorf("not rolled back:\n%s", res)
		}
		lives(t, "service", "old", "demo", false)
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
