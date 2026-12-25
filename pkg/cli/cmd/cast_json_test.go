package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// eventServer and serviceServer serve what a crashServer has.
type eventServer struct {
	generated.UnimplementedEventServiceServer
	from *crashServer
}

func (s eventServer) ListEvents(ctx context.Context, req *generated.ListEventsRequest) (*generated.ListEventsResponse, error) {
	return s.from.ListEvents(ctx, req)
}

func (s eventServer) ListInstanceFailures(ctx context.Context, req *generated.ListInstanceFailuresRequest) (*generated.ListInstanceFailuresResponse, error) {
	return s.from.ListInstanceFailures(ctx, req)
}

type serviceServer struct {
	generated.UnimplementedServiceServiceServer
	from *crashServer
}

func (s serviceServer) GetService(ctx context.Context, req *generated.GetServiceRequest) (*generated.ServiceResponse, error) {
	resp, err := s.from.GetService(ctx, req)
	if err == nil {
		resp.Service.Scale = 1 // as the file cast asks
	}
	return resp, err
}

// startCrashServer has the CLI talk to a server with those events and services,
// and returns its releases and a file to cast.
func startCrashServer(t *testing.T, crashes *crashServer, more ...func(*grpc.Server)) (*planServer, string) {
	t.Helper()
	s, addr := startPlanServer(t, func(srv *grpc.Server) {
		generated.RegisterEventServiceServer(srv, eventServer{from: crashes})
		generated.RegisterServiceServiceServer(srv, serviceServer{from: crashes})
		for _, register := range more {
			register(srv)
		}
	})
	s.plan.Changes = append(s.plan.Changes, &generated.PlannedChange{
		Ref:    &generated.OwnerRef{ResourceType: "service", Namespace: "prod", Name: "web"},
		Action: generated.Action_ACTION_CREATE, Replaces: &generated.ServiceVersion{},
	})
	old := crashPollInterval
	crashPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { crashPollInterval = old })
	writeCLIConfig(t, "contexts: {}\n")
	oldServer := viper.GetString("contexts.default.server")
	viper.Set("contexts.default.server", addr)
	t.Cleanup(func() { viper.Set("contexts.default.server", oldServer) })
	file := filepath.Join(t.TempDir(), "web.yaml")
	writeFile(t, file, "service: {name: web, image: nginx, scale: 1}\n")
	return s, file
}

// The error can quote what a container was started with.
func TestCast_ErrorIsSafeToPrint(t *testing.T) {
	s, file := startCrashServer(t, newCrashServer())
	s.during = func() error {
		return status.Error(codes.FailedPrecondition, "release verify: no \x1b]0;title\x07such file")
	}
	err := runCast(context.Background(), []string{file}, optsNS("prod", &castOptions{timeoutStr: "10s", yes: true}))
	assert.EqualError(t, err, "release verify: no ]0;titlesuch file")
}

func TestCast_JSONIsAloneOnStdout(t *testing.T) {
	crashes := newCrashServer()
	s, file := startCrashServer(t, crashes)
	s.during = func() error { crashes.emit(crash("web-a", 3, 1)); return nil }
	errFile, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	oldErr := os.Stderr
	os.Stderr = errFile
	defer func() { os.Stderr = oldErr }()
	out := captureStdout(t, func() {
		err = runCast(context.Background(), []string{file},
			optsNS("prod", &castOptions{timeoutStr: "10s", yes: true, output: "json"}))
	})
	os.Stderr = oldErr
	require.NoError(t, err)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &parsed), "stdout:\n%s", out)
	_, err = errFile.Seek(0, io.SeekStart)
	require.NoError(t, err)
	shown, err := io.ReadAll(errFile)
	require.NoError(t, err)
	assert.Contains(t, stripANSI(string(shown)), "✗ web-a: its container exited with code 3")
}

// A detached cast doesn't wait, so nothing may hold it up.
func TestCast_DetachedDoesNotWatch(t *testing.T) {
	crashes := newCrashServer()
	s, file := startCrashServer(t, crashes)
	s.during = func() error { crashes.emit(crash("web-a", 3, 1)); return nil }
	out := captureStdout(t, func() {
		require.NoError(t, runCast(context.Background(), []string{file},
			optsNS("prod", &castOptions{timeoutStr: "10s", yes: true, detach: true})))
	})
	assert.NotContains(t, out, "✗")
	assert.Zero(t, crashes.called("events"))
}

func TestRollback_ShowsCrashes(t *testing.T) {
	crashes := newCrashServer()
	s, _ := startCrashServer(t, crashes)
	s.during = func() error { crashes.emit(crash("web-a", 3, 1)); return nil }

	root := t.TempDir()
	require.NoError(t, os.MkdirAll(root+"/casts", 0o755))
	writeFile(t, root+"/runeset.yaml", "name: app\nversion: 0.1.0\n")
	writeFile(t, root+"/casts/web.yaml", "service: {name: web, image: nginx, scale: 1}\n")
	archive := filepath.Join(t.TempDir(), "app.runeset.tgz")
	require.NoError(t, tarGzDir(root, archive))
	opts := optsNS("prod", &castOptions{releaseName: "app", timeoutStr: "10s", yes: true})
	rc, err := resolvePackageArchive(archive, opts)
	require.NoError(t, err)
	defer rc.cleanup()
	rendered, err := renderRunesetValues(rc, opts, map[string]interface{}{})
	require.NoError(t, err)
	revision := func(number int32, digest string) *generated.Release {
		return &generated.Release{Name: "app", Namespace: "prod", Revision: number, Status: "deployed", RenderedDigest: digest,
			CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
			Source: &generated.ReleaseSource{Type: string(types.RunesetSourceTypePackageArchive), Location: archive},
			Owns:   []*generated.OwnerRef{{ResourceType: "service", Namespace: "prod", Name: "web"}}}
	}
	s.history = []*generated.Release{revision(2, "other"), revision(1, rendered.digest)}

	out := captureStdout(t, func() { require.NoError(t, runReleaseRollback("prod", "app", 1, opts)) })
	assert.Contains(t, stripANSI(out), "✗ web-a: its container exited with code 3")
}
