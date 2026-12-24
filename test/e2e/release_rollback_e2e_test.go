//go:build e2e
// +build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/test/e2e/harness"
)

// The service is named after the release, not the runeset, so rendering with
// the wrong name would replace it.
const rollbackWeb = `service:
  name: "{{ context:releaseName }}-web"
  image: "{{ values:image }}"
  scale: {{ values:scale }}
  env:
    VERSION: "{{ values:ver }}"
    LIMIT: "{{ values:limit }}"
`

const rollbackDB = `volume:
  name: "{{ context:releaseName }}-data"
  size: 1Gi
  storageClassName: local
  accessMode: ReadWriteOnce
service:
  name: "{{ context:releaseName }}-db"
  image: nginx:alpine
  scale: 0
  volumes:
    - name: data
      mountPath: /data
      claim:
        name: "{{ context:releaseName }}-data"
`

// rollbackPackage writes a runeset package to path, with ver as the default
// version and any extra casts.
func rollbackPackage(t *testing.T, path, ver string, extra ...string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"runeset.yaml": "name: app\nversion: 0.1.0\ndefaults:\n  image: nginx:alpine\n  scale: 0\n" +
			"  limit: 10485760\n  ver: " + ver + "\n",
		"casts/web.yaml": rollbackWeb,
	}
	for _, body := range extra {
		files["casts/extra.yaml"] = body
	}
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	packRuneset(t, root, path)
	return path
}

func packRuneset(t *testing.T, root, path string) {
	t.Helper()
	cmd := exec.Command("tar", "-czf", path, "-C", root, "runeset.yaml", "casts")
	// macOS tar adds ._ files otherwise.
	cmd.Env = append(os.Environ(), "COPYFILE_DISABLE=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, out)
	}
}

type rollbackCase struct {
	*testing.T
	cli     *harness.CLI
	release string
	dir     string
}

func (c rollbackCase) pkg(file, ver string, extra ...string) string {
	return rollbackPackage(c.T, filepath.Join(c.dir, file+".runeset.tgz"), ver, extra...)
}

func (c rollbackCase) cast(pkg string, args ...string) {
	c.Helper()
	c.cli.MustRun(c.T, append([]string{"cast", pkg, "--release", c.release, "--yes"}, args...)...)
}

func (c rollbackCase) rollback(args ...string) {
	c.Helper()
	c.cli.MustRun(c.T, append([]string{"release", "rollback", c.release}, args...)...)
}

// refused runs a rollback that must fail, saying want, without a new revision.
func (c rollbackCase) refused(want string, args ...string) {
	c.Helper()
	before := c.history()
	res := c.cli.Run(c.T, append([]string{"release", "rollback", c.release}, args...)...)
	if res.ExitCode == 0 {
		c.Fatalf("rollback %v succeeded, want it refused:\n%s", args, res.Stdout)
	}
	if !strings.Contains(res.Stdout+res.Stderr, want) {
		c.Errorf("rollback %v said:\n%s\nwant it to say %q", args, res.Stdout+res.Stderr, want)
	}
	if after := c.history(); after != before {
		c.Errorf("a refused rollback changed the history from\n%s\nto\n%s", before, after)
	}
}

func (c rollbackCase) history() string {
	c.Helper()
	return c.cli.MustRun(c.T, "release", "history", c.release).Stdout
}

// live asserts the service the release owns runs with VERSION=ver.
func (c rollbackCase) live(ver string) {
	c.Helper()
	out := c.cli.MustRun(c.T, "get", "service", c.release+"-web", "-o", "yaml").Stdout
	if !strings.Contains(out, "VERSION: "+ver+"\n") {
		c.Errorf("%s-web is not at version %s:\n%s", c.release, ver, out)
	}
	if !strings.Contains(out, `LIMIT: "10485760"`) {
		c.Errorf("%s-web has the wrong LIMIT:\n%s", c.release, out)
	}
}

func TestReleaseRollback(t *testing.T) {
	ctx := harness.New(t)
	for name, run := range map[string]func(rollbackCase){
		"default":   rollbackDefault,
		"values":    rollbackKeepsValues,
		"rebuilt":   rollbackRefusesRebuiltPackage,
		"atomic":    rollbackAfterFailedAtomic,
		"prune":     rollbackAsksBeforePruning,
		"dropped":   rollbackToOneThatPruned,
		"first":     rollbackRefusesFirstRevision,
		"directory": rollbackRefusesDirectory,
		"reinstall": rollbackAfterDelete,
		"purged":    rollbackIgnoresPurgedHistory,
		"failed":    rollbackAfterFailedCast,
		"cancelled": rollbackAsCancelSays,
		"by-hand":   rollbackAfterCastingOldAgain,
		"secrets":   rollbackSaysWhatSecretsGet,
		"meanwhile": rollbackAppliesOnlyTheShownPlan,
		"preparing": rollbackStopsIfTheReleaseChangesFirst,
	} {
		t.Run(name, func(t *testing.T) {
			run(rollbackCase{T: t, cli: ctx.CLI, release: name, dir: t.TempDir()})
		})
	}
}

func rollbackDefault(c rollbackCase) {
	for _, ver := range []string{"one", "two", "three"} {
		c.cast(c.pkg(ver, ver))
	}
	c.rollback()
	c.live("two")
	// Not three, the version the first rollback left.
	c.rollback()
	c.live("one")
	c.refused("nothing different was deployed before revision 1, which revision 5 restored")
	c.rollback("--to", "3")
	c.live("three")
}

func rollbackKeepsValues(c rollbackCase) {
	pkg := c.pkg("app", "default")
	c.cast(pkg, "--set", "ver=one")
	c.cast(pkg, "--set", "ver=two")
	c.rollback()
	c.live("one")
}

func rollbackRefusesRebuiltPackage(c rollbackCase) {
	c.cast(c.pkg("app", "one"))
	c.cast(c.pkg("app", "two"))
	// Only a default changed, and the recorded values still have the old one.
	c.rollback()
	c.live("one")

	c.cast(c.pkg("app", "three", "configmap:\n  name: rebuilt\n  data:\n    - key: k\n      value: v\n"))
	c.refused("no longer gives what the revision deployed")
	c.refused("cast the old version again", "--to", "2")
	c.live("three")
}

func rollbackAfterFailedAtomic(c rollbackCase) {
	c.cast(c.pkg("one", "one"))
	c.cast(c.pkg("two", "two"))
	res := c.cli.Run(c.T, "cast", c.pkg("bad", "bad"), "--release", c.release, "--yes", "--atomic",
		"--set", "scale=1", "--set", "image=127.0.0.1:1/none:1")
	if res.ExitCode == 0 {
		c.Fatalf("cast of an image that can't be pulled succeeded:\n%s", res.Stdout)
	}
	c.rollback()
	c.live("two")
}

// The command that a cancel prints works as it is.
func rollbackAsCancelSays(c rollbackCase) {
	never := `service:
  name: "{{ context:releaseName }}-never"
  image: busybox:1.36
  command: sh
  args: ["-c", "sleep 3600"]
  scale: 1
  health:
    readiness:
      type: tcp
      port: 9999
      intervalSeconds: 5
`
	c.cast(c.pkg("one", "one"))
	c.cast(c.pkg("two", "two"))
	bad := c.pkg("bad", "bad", never)
	for _, to := range []string{"2", "4"} { // 4 is the first rollback
		c.cast(bad, "--detach")
		out := c.cli.MustRun(c.T, "release", "cancel", c.release).Stdout
		_, hint, _ := strings.Cut(out, "go back with `rune ")
		command, _, found := strings.Cut(hint, "`")
		if !found || !strings.HasSuffix(command, "--to "+to) {
			c.Fatalf("the cancel doesn't say how to go back to revision %s:\n%s", to, out)
		}
		if res := c.cli.RunAtPrompt(c.T, "Only 'yes'", func() {}, "yes", strings.Fields(command)...); res.ExitCode != 0 {
			c.Fatalf("%s failed: %s", command, res)
		}
		c.live("two")
	}
}

func rollbackAsksBeforePruning(c rollbackCase) {
	c.cast(c.pkg("one", "one", "configmap:\n  name: mode\n  data:\n    - key: mode\n      value: \"{{ context:mode }}\"\n"))
	c.cast(c.pkg("two", "two", rollbackDB))
	c.refused("requires confirmation")

	before := c.history()
	out := c.cli.MustRun(c.T, "release", "rollback", c.release, "--dry-run").Stdout
	if !strings.Contains(out, "service/"+c.release+"-db") || !strings.Contains(out, "nothing was rolled back") {
		c.Errorf("the dry run doesn't show what it would prune:\n%s", out)
	}
	if after := c.history(); after != before {
		c.Errorf("a dry run changed the history from\n%s\nto\n%s", before, after)
	}
	c.live("two")
	c.cli.MustRun(c.T, "get", "service", c.release+"-db")
	c.cli.MustRun(c.T, "get", "volume", c.release+"-data")

	c.rollback("--yes")
	c.live("one")
	// The rollback only starts the deletion of a service.
	for end := time.Now().Add(harness.DefaultConvergeTimeout); ; time.Sleep(100 * time.Millisecond) {
		res := c.cli.Run(c.T, "get", "service", c.release+"-db")
		if res.ExitCode != 0 && res.Contains("not found") {
			break
		}
		if time.Now().After(end) {
			c.Fatalf("%s-db is still there: %s", c.release, res)
		}
	}
}

// While each prompt shows one prune, another cast gives the release a second
// thing to prune.
func rollbackAppliesOnlyTheShownPlan(c rollbackCase) {
	extra := func(n string) string {
		return "configmap:\n  name: " + n + "\n  data:\n    - key: k\n      value: v\n"
	}
	one, two := c.pkg("one", "one"), c.pkg("two", "two", extra("first"))
	three := c.pkg("three", "three", extra("first")+"---\n"+extra("second"))
	for _, args := range [][]string{
		{"cast", one, "--release", c.release}, // in the end revision 3
		{"release", "rollback", c.release, "--to", "3"},
	} {
		c.cast(two)
		res := c.cli.RunAtPrompt(c.T, "Only 'yes'", func() { c.cast(three) }, "yes", args...)
		if res.ExitCode == 0 || !res.Contains("the plan has changed") || !res.Contains("second") {
			c.Errorf("want it refused, with the new plan: %s", res)
		}
		c.live("three")
		c.cli.MustRun(c.T, "get", "configmap", "first")
		c.cli.MustRun(c.T, "get", "configmap", "second")

		if res := c.cli.RunAtPrompt(c.T, "Only 'yes'", func() {}, "yes", args...); res.ExitCode != 0 {
			c.Errorf("an unchanged plan was refused: %s", res)
		}
		c.live("one")
	}
}

// The rollback reads the release, then fetches the package. A named pipe in its
// place holds it there while the release changes.
func rollbackStopsIfTheReleaseChangesFirst(c rollbackCase) {
	for name, change := range map[string]func(c rollbackCase){
		"cast":      func(c rollbackCase) { c.cast(c.pkg("three", "three")) },
		"uninstall": func(c rollbackCase) { c.cli.MustRun(c.T, "release", "delete", c.release, "--yes") },
		"purge":     func(c rollbackCase) { c.cli.MustRun(c.T, "release", "delete", c.release, "--yes", "--purge") },
	} {
		c := rollbackCase{T: c.T, cli: c.cli, release: c.release + "-" + name, dir: c.T.TempDir()}
		one := c.pkg("one", "one")
		c.cast(one)
		c.cast(c.pkg("two", "two"))

		var after string
		res := c.whileFetching(one, func() { change(c); after = c.history() },
			"release", "rollback", c.release, "--to", "1", "--yes")
		if res.ExitCode == 0 || !res.Contains("the release has changed") {
			c.Errorf("%s: want it refused: %s", name, res)
		}
		if got := c.history(); got != after {
			c.Errorf("%s: the refused rollback changed the history from\n%s\nto\n%s", name, after, got)
		}
	}
}

// whileFetching runs a command that reads pkg, and calls change once it does.
func (c rollbackCase) whileFetching(pkg string, change func(), args ...string) harness.Result {
	c.Helper()
	data, err := os.ReadFile(pkg)
	if err != nil {
		c.Fatal(err)
	}
	if err := os.Remove(pkg); err != nil {
		c.Fatal(err)
	}
	if err := syscall.Mkfifo(pkg, 0o600); err != nil {
		c.Fatal(err)
	}
	done := make(chan harness.Result, 1)
	go func() { done <- c.cli.Run(c.T, args...) }()
	opened := make(chan *os.File, 1)
	go func() {
		f, _ := os.OpenFile(pkg, os.O_WRONLY, 0) // blocks until the command opens it
		opened <- f
	}()
	select {
	case f := <-opened:
		change()
		_, err = f.Write(data)
		f.Close()
		if err != nil {
			c.Fatal(err)
		}
		return <-done
	case res := <-done:
		c.Fatalf("it finished without fetching the package: %s", res)
		return res
	}
}

func rollbackToOneThatPruned(c rollbackCase) {
	c.cast(c.pkg("one", "one", "configmap:\n  name: dropped\n  data:\n    - key: k\n      value: v\n"))
	c.cast(c.pkg("two", "two"))
	c.cast(c.pkg("three", "three"))
	c.rollback()
	c.live("two")
	if res := c.cli.Run(c.T, "get", "configmap", "dropped"); res.ExitCode == 0 {
		c.Errorf("rolling back to a revision without the configmap brought it back:\n%s", res.Stdout)
	}
	c.rollback()
	c.live("one")
	c.cli.MustRun(c.T, "get", "configmap", "dropped")
}

func rollbackRefusesFirstRevision(c rollbackCase) {
	c.cast(c.pkg("one", "one"))
	c.refused("nothing different was deployed before revision 1")
	c.refused("revision 9 is not in its history", "--to", "9")
	c.live("one")
}

func rollbackRefusesDirectory(c rollbackCase) {
	file := writeManifest(c.T, "configmap:\n  name: loose\n  data:\n    - key: k\n      value: one\n")
	c.cast(file)
	c.cast(file)
	c.refused("cast from local files", "--to", "1")
}

func rollbackAfterDelete(c rollbackCase) {
	c.cast(c.pkg("one", "one"))
	c.cli.MustRun(c.T, "release", "delete", c.release, "--yes")
	c.refused("pass --to with the revision to install again")
	c.rollback("--to", "1")
	c.live("one")
}

func rollbackIgnoresPurgedHistory(c rollbackCase) {
	c.cast(c.pkg("old", "old"))
	c.cast(c.pkg("older", "older"))
	c.cli.MustRun(c.T, "release", "delete", c.release, "--yes", "--purge")
	c.cast(c.pkg("one", "one"))
	c.refused("nothing different was deployed before revision 1")
	c.live("one")
}

func rollbackAfterFailedCast(c rollbackCase) {
	c.cast(c.pkg("one", "one"))
	c.cli.Run(c.T, "cast", c.pkg("bad", "bad"), "--release", c.release, "--yes",
		"--set", "scale=1", "--set", "image=127.0.0.1:1/none:1")
	c.rollback()
	c.live("one")

	if res := c.cli.Run(c.T, "release", "rollback", c.release, "--to", "2"); res.ExitCode == 0 {
		c.Fatalf("rollback to an image that can't be pulled succeeded:\n%s", res.Stdout)
	}
	c.refused("To try it again, pass --to 2. To go further back, pass --to 1")
	c.rollback("--to", "1")
	c.live("one")
}

func rollbackAfterCastingOldAgain(c rollbackCase) {
	pkg := c.pkg("app", "default")
	for _, ver := range []string{"base", "low", "mid", "low"} {
		c.cast(pkg, "--set", "ver="+ver)
	}
	// Not base: nothing says revision 4 was a rollback to 2.
	c.refused("If it was one, pass --to 1. If not, pass --to 3")
	c.rollback("--to", "3")
	c.live("mid")
}

func rollbackSaysWhatSecretsGet(c rollbackCase) {
	base := func(pw string) string {
		return writeManifest(c.T, "secret:\n  name: base\n  type: static\n  data:\n    - key: pw\n      value: "+pw+"\n")
	}
	secret := func(name, value string) string {
		return "secret:\n  name: " + name + "\n  type: static\n  data:\n    - key: v\n      value: \"" + value + "\"\n"
	}
	c.cli.MustRun(c.T, "cast", base("base-old"), "--release", "base")
	c.cast(c.pkg("one", "one", secret("own", "own-old")+secret("url", "{{ secret:base/pw }}")))
	c.cli.MustRun(c.T, "cast", base("base-new"), "--release", "base")
	c.cast(c.pkg("two", "two", secret("own", "own-new")+secret("url", "{{ secret:base/pw }}")))

	out := c.cli.MustRun(c.T, "release", "rollback", c.release).Stdout
	for _, want := range []string{
		"These secrets go back to their contents at revision 1: default/own",
		"use their current values: default/url (from default/base)",
	} {
		if !strings.Contains(out, want) {
			c.Errorf("rollback said:\n%s\nwant it to say %q", out, want)
		}
	}
	for name, want := range map[string]string{"own": "own-old", "url": "base-new"} {
		if got := c.cli.MustRun(c.T, "secret", "reveal", name).Stdout; !strings.Contains(got, want) {
			c.Errorf("secret %s = %s, want %s", name, got, want)
		}
	}

	c.cli.MustRun(c.T, "release", "delete", "base", "--yes")
	c.refused("nothing was changed", "--to", "2")
	c.refused("secret not found: default/base. Create it", "--to", "2")
}
