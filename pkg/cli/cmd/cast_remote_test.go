package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// runesetArchive holds files, all with the same contents. One given as
// "name -> target" is a link.
func runesetArchive(t *testing.T, files ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range files {
		if name, target, ok := strings.Cut(name, " -> "); ok {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Linkname: target, Typeflag: tar.TypeSymlink}))
			continue
		}
		body := "name: app\nversion: 0.1.0\n"
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}))
		_, err := io.WriteString(tw, body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}

// remoteTemp gives the test its own temp directory, and returns a check that
// nothing is left in it.
func remoteTemp(t *testing.T) func() {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return func() {
		t.Helper()
		left, err := filepath.Glob(filepath.Join(dir, "*"))
		require.NoError(t, err)
		require.Empty(t, left, "left in the temp directory")
	}
}

func TestResolveRemoteArchive(t *testing.T) {
	clean := remoteTemp(t)
	archive := runesetArchive(t, "runeset.yaml")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		switch {
		case r.URL.Path == "/cut.runeset.tgz":
			w.Header().Set("Content-Length", fmt.Sprint(len(archive)))
			_, _ = w.Write(archive[:len(archive)/2])
		case user != "me" || pass != "hunter2":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			_, _ = w.Write(archive)
		}
	}))
	defer srv.Close()

	rc, err := resolveRemoteArchive(strings.Replace(srv.URL, "://", "://me:hunter2@", 1)+"/app.runeset.tgz", &castOptions{})
	require.NoError(t, err)
	require.Equal(t, "app", rc.releaseName)
	require.Equal(t, types.ReleaseSource{Type: types.RunesetSourceTypeRemoteArchive, Location: srv.URL + "/app.runeset.tgz"},
		rc.source, "the recorded source must not hold the password")
	rc.cleanup()

	_, err = resolveRemoteArchive(srv.URL+"/app.runeset.tgz", &castOptions{})
	require.ErrorContains(t, err, "401")
	_, err = resolveRemoteArchive(srv.URL+"/cut.runeset.tgz", &castOptions{})
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	clean()
}

func TestRefusesAPackageWithLinkedCastsOrValues(t *testing.T) {
	clean := remoteTemp(t)
	for _, link := range []string{"casts -> ../casts", "./casts/b.yaml -> ../b.yaml", "values/prod.yaml -> ../prod.yaml"} {
		archive := runesetArchive(t, "runeset.yaml", "values.yaml -> x", link)
		path := filepath.Join(t.TempDir(), "app.runeset.tgz")
		require.NoError(t, os.WriteFile(path, archive, 0o600))
		_, err := resolvePackageArchive(path, &castOptions{})
		require.ErrorContains(t, err, "is a link", link)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
		_, err = resolveRemoteArchive(srv.URL+"/app.runeset.tgz", &castOptions{})
		srv.Close()
		require.ErrorContains(t, err, "is a link", link)
	}
	clean()
}

func TestExtractRunesetArchive_LeavesNothingBehindOnFailure(t *testing.T) {
	clean := remoteTemp(t)
	whole := runesetArchive(t, "runeset.yaml", "casts/b.yaml")
	for name, archive := range map[string][]byte{
		"unsafe": runesetArchive(t, "runeset.yaml", "../evil"),
		"cut":    whole[:len(whole)-20],
	} {
		path := filepath.Join(t.TempDir(), "app.runeset.tgz")
		require.NoError(t, os.WriteFile(path, archive, 0o600))
		_, _, err := extractRunesetArchive(path, nil)
		require.Error(t, err, name)
	}
	clean()
}

func TestResolveGitHub(t *testing.T) {
	clean := remoteTemp(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/org/repo/tar.gz/v1", "/org/repo/tar.gz/main", "/org/repo/tar.gz/feature/x", "/org/repo/tar.gz/fix#12":
			_, _ = w.Write(runesetArchive(t, "repo-sha/runeset.yaml", "repo-sha/sets/app/runeset.yaml", "repo-sha/README.md",
				// Neither is among the casts and values of sets/app.
				"repo-sha/casts/shared.yaml -> ../shared.yaml", "repo-sha/sets/app/LICENSE -> ../../LICENSE",
				"repo-sha/sets/linked/runeset.yaml", "repo-sha/sets/linked/casts/b.yaml -> ../../../shared/b.yaml"))
		case "/org/repo/tar.gz/page":
			_, _ = io.WriteString(w, "<html>")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	old := githubArchives
	githubArchives = srv.URL
	defer func() { githubArchives = old }()

	for source, ref := range map[string]string{
		"github.com/org/repo/sets/app@v1":         "v1",
		"https://github.com/org/repo/sets/app@v1": "v1",
		"github.com/org/repo/sets/app/@feature/x": "feature/x",
		"github.com/org/repo/sets/app":            "main",
		"https://github.com/org/repo/sets/app":    "main",
		"github.com/org/repo/sets/app@fix#12":     "fix#12",
	} {
		rc, err := resolveCastSource([]string{source}, &castOptions{})
		require.NoError(t, err, source)
		require.Equal(t, types.ReleaseSource{Type: types.RunesetSourceTypeGitHub, Location: source, Ref: ref}, rc.source)
		require.FileExists(t, filepath.Join(rc.runesetRoot, "runeset.yaml"))
		require.True(t, strings.HasSuffix(rc.runesetRoot, "repo-sha/sets/app"), rc.runesetRoot)
		require.NoFileExists(t, filepath.Join(rc.runesetRoot, "../../README.md"), "only the runeset is unpacked")
		rc.cleanup()
	}
	for source, want := range map[string]string{
		"github.com/org/repo@gone":                      `github.com/org/repo has no branch, tag or commit "gone", doesn't exist, or is private`,
		"github.com/org/none":                           "is main without one",
		"github.com/org/repo@page":                      "not a .tgz archive",
		"github.com/org/repo/nothing@v1":                `no runeset.yaml in "/nothing" of github.com/org/repo at v1`,
		"github.com/org/repo@v1":                        "casts/shared.yaml is a link",
		"github.com/org/repo/sets/linked@v1":            "casts/b.yaml is a link",
		"github.com/org/repo/../../..@v1":               "unsafe path",
		"github.com/org":                                "expected github.com/org/repo/path@ref",
		"https://example.com/github.com/org/repo/x@v1":  "expected github.com/org/repo/path@ref",
		"https://me:hunter2@github.com/org/repo/app@v1": "without a username, password or query",
		"https://github.com/org/repo/app@v1?token=x":    "without a username, password or query",
	} {
		_, err := resolveCastSource([]string{source}, &castOptions{})
		require.ErrorContains(t, err, want, source)
		require.NotContains(t, err.Error(), "hunter2")
	}
	clean()
}

// Anyone who can see a release can see its source, and CI logs keep errors.
func TestPackageURLSecretsAreNotShownOrRecorded(t *testing.T) {
	clean := remoteTemp(t)
	archive := runesetArchive(t, "runeset.yaml")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/redirect":
			w.Header().Set("Location", "https://host:hunter2/")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/page":
			_, _ = io.WriteString(w, "<html>")
		case r.URL.Query().Get("token") != "hunter2":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			_, _ = w.Write(archive)
		}
	}))
	defer srv.Close()
	useTransport(t, srv)

	for source, recorded := range map[string]string{
		"/app.runeset.tgz?token=hunter2":                "/app.runeset.tgz",
		"/App.Runeset.TGZ?token=hunter2#hunter2":        "/App.Runeset.TGZ",
		"/download?token=hunter2&file=app.runeset.tgz":  "/download",
		"/app.runeset.tgz?token=hunter2&x=.runeset.tgz": "/app.runeset.tgz",
		"/app@1.2/app.runeset.tgz?token=hunter2":        "/app@1.2/app.runeset.tgz",
	} {
		rc, err := resolveCastSource([]string{srv.URL + source}, &castOptions{})
		require.NoError(t, err, source)
		require.Equal(t, srv.URL+recorded, rc.source.Location)
		rc.cleanup()
	}

	gone := httptest.NewServer(nil)
	gone.Close()
	nobody := strings.TrimPrefix(gone.URL, "http://")
	for _, source := range []string{
		"https://hunter2@" + nobody + "/app.runeset.tgz",
		"https://me:hunter2@" + nobody + "/app.runeset.tgz?token=hunter2",
		"https://me:%zzhunter2@host/app.runeset.tgz",
		"https://me:hunter2%zz@host/app.zip",
		"https://me:hunter2@host/app.zip?hunter2#hunter2",
		"https://me:/hunter2@github.com/org/repo/app.runeset.tgz",
		"http://me:hunter2@host/app.runeset.tgz",
		"HTTPS://me:hunter2@host/app.runeset.tgz",
		"me:hunter2@host/app.runeset.tgz",
		"https:/me:hunter2@host/app.runeset.tgz",
		"me:hunter2@host/app.runeset.tgz?u=https://host",
		"github.com/org/repo/app@v1?token=hunter2",
		srv.URL + "/redirect?f=.runeset.tgz",
		srv.URL + "/page?token=hunter2&f=.runeset.tgz",
		srv.URL + "/app.runeset.tgz?nottoken=hunter2",
	} {
		for _, args := range [][]string{{source}, {source, "other.yaml"}} {
			_, err := resolveCastSource(args, &castOptions{releaseName: "app"})
			require.Error(t, err, source)
			require.NotContains(t, err.Error(), "hunter2")
		}
	}
	clean()
}

func TestResolveCastSource_OnlyHTTPSURLs(t *testing.T) {
	for source, shown := range map[string]string{"http://example.com/app.runeset.tgz": "http://…", "HTTPS://example.com/x": "HTTPS://…"} {
		for _, args := range [][]string{{source}, {source, "a.yaml"}} {
			_, err := resolveCastSource(args, &castOptions{releaseName: "app"})
			require.ErrorContains(t, err, `"`+shown+`": a URL must start with https://`)
		}
	}
}

func TestRollbackSaysURLSecretsAreNotStored(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer srv.Close()
	_, err := reproducibleSource(types.ReleaseSource{Type: types.RunesetSourceTypeRemoteArchive, Location: srv.URL}, &castOptions{})
	require.ErrorContains(t, err, "401")
	require.ErrorContains(t, err, "aren't stored with the release")
}

// useTransport makes downloads trust srv.
func useTransport(t *testing.T, srv *httptest.Server) {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old })
}

func TestDownloadRunesetArchive_Redirects(t *testing.T) {
	clean := remoteTemp(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Referer() != "" {
			t.Errorf("%s was sent the previous URL: %s", r.URL, r.Referer())
		}
		left, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if left == 0 {
			_, _ = w.Write([]byte("x"))
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/%d?token=x", left-1), http.StatusFound)
	}))
	defer srv.Close()

	path, err := downloadRunesetArchive(srv.URL + "/9?token=x")
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	_, err = downloadRunesetArchive(srv.URL + "/10?token=x")
	require.ErrorContains(t, err, "too many redirects")
	clean()
}

func TestDownloadRunesetArchive_StopsOnlyWhenNothingArrives(t *testing.T) {
	clean := remoteTemp(t)
	old := downloadStall
	downloadStall = time.Second
	defer func() { downloadStall = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/silent" {
			<-r.Context().Done()
			return
		}
		time.Sleep(700 * time.Millisecond)
		w.(http.Flusher).Flush()
		time.Sleep(700 * time.Millisecond)
		for range 5 { // longer than the limit in all
			_, _ = w.Write([]byte("x"))
			w.(http.Flusher).Flush()
			time.Sleep(200 * time.Millisecond)
		}
		if r.URL.Path == "/stuck" {
			<-r.Context().Done()
		}
	}))
	defer srv.Close()

	path, err := downloadRunesetArchive(srv.URL + "/slow")
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
	for _, path := range []string{"/silent", "/stuck"} {
		_, err := downloadRunesetArchive(srv.URL + path)
		require.ErrorContains(t, err, "nothing received for 1s", path)
	}
	clean()
}

func TestExtractRunesetArchive_Limits(t *testing.T) {
	clean := remoteTemp(t)
	oldBytes, oldEntries := maxUnpackedBytes, maxUnpackedEntries
	defer func() { maxUnpackedBytes, maxUnpackedEntries = oldBytes, oldEntries }()
	one := int64(len("name: app\nversion: 0.1.0\n"))
	path := filepath.Join(t.TempDir(), "app.runeset.tgz")
	require.NoError(t, os.WriteFile(path, runesetArchive(t, "top/a", "top/b", "top/app/c", "top/app/d -> x"), 0o600))
	all := func(string) bool { return true }
	app := githubSource{path: "app"}.holds

	for _, tc := range []struct {
		bytes   int64
		entries int
		wanted  func(string) bool
		err     string
	}{
		{3 * one, 6, nil, ""}, // with top and top/app
		{3*one - 1, 6, nil, "unpacks to more than"},
		{3 * one, 5, all, "more than the limit of 5 files"},
		{3 * one, 4, app, ""},
		{3 * one, 3, app, "more than the limit of 3 files"},
		{3*one - 1, 4, app, "unpacks to more than"},
	} {
		maxUnpackedBytes, maxUnpackedEntries = tc.bytes, tc.entries
		dir, _, err := extractRunesetArchive(path, tc.wanted)
		if tc.err != "" {
			require.ErrorContains(t, err, tc.err)
			continue
		}
		require.NoError(t, err)
		require.NoError(t, os.RemoveAll(dir))
	}
	clean()
}

func TestLimitedEntries_CountsRepeats(t *testing.T) {
	old := maxUnpackedEntries
	t.Cleanup(func() { maxUnpackedEntries = old })
	maxUnpackedEntries = 2
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for range 3 {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "a"}))
	}
	require.NoError(t, tw.Close())
	next := limitedEntries(tar.NewReader(&buf), nil)
	for range 2 {
		_, err := next()
		require.NoError(t, err)
	}
	_, err := next()
	require.ErrorContains(t, err, "more than the limit of 2 files")
}

// An entry can claim any size without holding that much.
func TestLimitedEntries_TotalCannotOverflow(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "a", Size: 1}))
	_, _ = tw.Write([]byte("x"))
	require.NoError(t, tw.Flush())
	var sparse [512]byte // an old GNU sparse file, all of it a hole
	copy(sparse[0:], "b")
	copy(sparse[100:], "0000600\x00")
	copy(sparse[124:], "00000000000\x00")
	sparse[156] = 'S'
	copy(sparse[257:], "ustar  \x00")
	sparse[483] = 0x80
	binary.BigEndian.PutUint64(sparse[487:], math.MaxInt64)
	copy(sparse[148:], "        ")
	sum := 0
	for _, c := range sparse {
		sum += int(c)
	}
	copy(sparse[148:], fmt.Sprintf("%06o\x00 ", sum))
	buf.Write(sparse[:])
	buf.Write(make([]byte, 1024))

	next := limitedEntries(tar.NewReader(&buf), nil)
	hdr, err := next()
	require.NoError(t, err)
	require.Equal(t, "a", hdr.Name)
	_, err = next()
	require.ErrorContains(t, err, "unpacks to more than")
}

func TestDownloadRunesetArchive_KeepsTheArchiveCompressed(t *testing.T) {
	archive := runesetArchive(t, "runeset.yaml")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(archive)
	}))
	defer srv.Close()
	path, err := downloadRunesetArchive(srv.URL)
	require.NoError(t, err)
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, archive, got)
}

func TestGitHubSource_Holds(t *testing.T) {
	for source, held := range map[string]string{
		"github.com/o/r/app":            "r-sha/app r-sha/app/ r-sha/app/casts/b.yaml ./r-sha/app/x",
		"github.com/o/r":                "r-sha/ r-sha/app2/x r-sha/README.md",
		"github.com/o/r/":               "r-sha/README.md",
		"github.com/o/r/./a/../app/@v1": "r-sha/app/x",
	} {
		gh, err := parseGitHubSource(source)
		require.NoError(t, err)
		for _, name := range strings.Fields(held) {
			require.True(t, gh.holds(name), "%s: %s", source, name)
		}
		if gh.path != "" {
			require.False(t, gh.holds("r-sha/app2/x"), source)
			require.False(t, gh.holds("app/x"), source)
		}
	}
}

func TestDownloadRunesetArchive_RefusesARedirectToHTTP(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }))
	defer plain.Close()
	var target string
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/done" {
			_, _ = w.Write([]byte("x"))
			return
		}
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer secure.Close()
	useTransport(t, secure)

	target = plain.URL
	_, err := downloadRunesetArchive(secure.URL)
	require.ErrorContains(t, err, "refusing to be redirected from https to http")

	target = secure.URL + "/done"
	path, err := downloadRunesetArchive(secure.URL)
	require.NoError(t, err)
	require.NoError(t, os.Remove(path))
}

func TestCopyAtMost(t *testing.T) {
	for size, ok := range map[int]bool{0: true, 9: true, 10: true, 11: false, 50: false} {
		var dst bytes.Buffer
		err := copyAtMost(&dst, strings.NewReader(strings.Repeat("x", size)), 10)
		if ok {
			require.NoError(t, err, size)
			require.Equal(t, size, dst.Len())
		} else {
			require.ErrorContains(t, err, "larger than the limit of 10 bytes", size)
		}
	}
}

// Most of an archive can be headers that tar reads without returning an entry.
func TestExtractRunesetArchive_LimitsHeaders(t *testing.T) {
	clean := remoteTemp(t)
	oldBytes, oldEntries := maxUnpackedBytes, maxUnpackedEntries
	t.Cleanup(func() { maxUnpackedBytes, maxUnpackedEntries = oldBytes, oldEntries })
	maxUnpackedBytes, maxUnpackedEntries = 1000, 2

	path := filepath.Join(t.TempDir(), "app.runeset.tgz")
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "a", Format: tar.FormatPAX,
		PAXRecords: map[string]string{"RUNE.filler": strings.Repeat("x", 20_000)}}))
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))

	_, _, err := extractRunesetArchive(path, nil)
	require.ErrorContains(t, err, "unpacks to more than the limit")
	maxUnpackedBytes = 100_000
	dir, _, err := extractRunesetArchive(path, nil)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(dir))
	clean()
}

func TestResolveCastSource_HidesWhatMayHoldCredentials(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, source := range []string{
		"hunter2@github.com/org/repo", "host/a.runeset.tgz?token=hunter2", "//user:hunter2@host/a.runeset.tgz",
		" https://user:hunter2@host/a.runeset.tgz", "user:hunter2@host/a.yaml", "host?hunter2/[",
		"host/app.runeset.tgz#token=hunter2", "user:hunter2%40host/app.yaml", "github.com/user:hunter2@org/repo",
		"github.com/hunter2@org/repo", "github.com/org@hunter2",
	} {
		for _, args := range [][]string{{source}, {source, "b.yaml"}, {"b.yaml", source}} {
			_, err := resolveCastSource(args, &castOptions{releaseName: "app"})
			require.Error(t, err)
			if args[0] == source || len(args) == 1 {
				require.ErrorContains(t, err, "must start with https://")
			}
			require.NotContains(t, err.Error(), "hunter2")
		}
	}
	_, err := resolveCastSource([]string{"https://github.com/user:hunter2@org"}, &castOptions{})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "hunter2")
	_, err = resolveCastSource([]string{"nope.yaml"}, &castOptions{})
	require.ErrorContains(t, err, "nope.yaml")

	// They are fine in the name of a file or directory, and a ? in a pattern.
	require.NoError(t, os.Mkdir("team@1", 0o755))
	writeFile(t, "a?.yaml", "configmap: {name: a, data: {k: v}}\n")
	writeFile(t, "team@1/b1.yaml", "configmap: {name: b, data: {k: v}}\n")
	require.NoError(t, os.Mkdir("ab:", 0o755))
	writeFile(t, "ab:/c.yaml", "configmap: {name: c, data: {k: v}}\n")
	for _, args := range [][]string{{"a?.yaml"}, {"team@1"}, {"ab:/c.yaml"}, {"a?.yaml", "team@1/b?.yaml"}} {
		rc, err := resolveCastSource(args, &castOptions{releaseName: "app"})
		require.NoError(t, err, args)
		require.Len(t, rc.inlineFiles, len(args))
	}
}

func TestCredentialsInPath(t *testing.T) {
	for path, want := range map[string]bool{
		"org/repo": false, "org/repo/pa:th@v1": false, "/org/repo@v1": false,
		"user:pass@org/repo": true, "/token@org/repo": true, "org@token": true,
	} {
		require.Equal(t, want, credentialsInPath(path), path)
	}
}
