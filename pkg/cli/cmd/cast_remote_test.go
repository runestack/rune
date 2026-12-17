package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		_, _, err := extractRunesetArchive(path)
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
		rc.cleanup()
	}
	for source, want := range map[string]string{
		"github.com/org/repo@gone":                      "github.com/org/repo at gone: download failed: 404",
		"github.com/org/repo/nothing@v1":                `no runeset.yaml in "/nothing" of github.com/org/repo at v1`,
		"github.com/org/repo@v1":                        "casts/shared.yaml is a link",
		"github.com/org/repo/sets/linked@v1":            "casts/b.yaml is a link",
		"github.com/org/repo/../../..@v1":               "unsafe path",
		"github.com/org":                                "expected github.com/org/repo/path@ref",
		"https://example.com/github.com/org/repo/x@v1":  "expected github.com/org/repo/path@ref",
		"https://me:hunter2@github.com/org/repo/app@v1": "expected github.com/org/repo/path@ref",
	} {
		_, err := resolveCastSource([]string{source}, &castOptions{})
		require.ErrorContains(t, err, want, source)
	}
	clean()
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
	old := http.DefaultTransport
	http.DefaultTransport = secure.Client().Transport
	defer func() { http.DefaultTransport = old }()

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
