//go:build e2e
// +build e2e

package harness

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

const (
	defaultReadyTimeout = 60 * time.Second
	readyPollInterval   = 100 * time.Millisecond
	shutdownGrace       = 5 * time.Second
	maxStartAttempts    = 3
)

var errExitedEarly = errors.New("runed exited before becoming ready")

// Server is a real runed process owned by a single test.
type Server struct {
	GRPCAddr string
	HTTPAddr string
	DataDir  string
	LogPath  string

	cmd     *exec.Cmd
	logFile *os.File
	stopped bool
	tls     bool

	// waitDone closes once the single Wait goroutine reaps the
	// process; waitErr is valid after that. One reaper avoids the
	// Wait-called-twice trap between readiness checks and Stop.
	waitDone chan struct{}
	waitErr  error
}

// startServer builds (once), configures and spawns runed, then blocks
// until it is ready. Cleanup is registered on t.
func startServer(t *testing.T, opts Options) *Server {
	t.Helper()
	s, err := launchServer(t, opts, pickServerAddrs)
	if err != nil {
		// Cleanup will dump the log; fail with the proximate cause.
		t.Fatalf("harness: runed not ready: %v", err)
	}
	return s
}

// launchServer starts runed on the addresses pick returns. Another process
// can take one of them before runed binds it, so that failure alone is
// retried on new addresses; any other is returned at once.
func launchServer(t *testing.T, opts Options, pick func(*testing.T) serverAddrs) (*Server, error) {
	t.Helper()
	for attempt := 1; ; attempt++ {
		addrs := pick(t)
		s := spawnServer(t, opts, addrs)
		err := s.waitReady(readyTimeout())
		if attempt == maxStartAttempts || !errors.Is(err, errExitedEarly) {
			return s, err
		}
		logs, logErr := s.Logs()
		if logErr != nil {
			return s, err
		}
		port := addrs.takenIn(logs)
		if port == "" {
			return s, err
		}
		reportRetry(t, port, attempt)
		s.Stop()
	}
}

// reportRetry says that runed's port was taken, also in the CI run's summary:
// the test goes on to pass, so a runed that sometimes clashes with itself
// would otherwise go unnoticed.
func reportRetry(t *testing.T, port string, attempt int) {
	t.Helper()
	msg := fmt.Sprintf("runed's %s port was already in use, so the harness started it again on new ports (attempt %d failed)", port, attempt)
	t.Logf("harness: %s", msg)
	path := os.Getenv("GITHUB_STEP_SUMMARY")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Logf("harness: write the CI summary: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "- ⚠️ `%s`: %s. Seen often, or always on the same port, this may be a bug in runed.\n", t.Name(), msg)
}

// spawnServer configures and starts one runed process in its own directory.
// Cleanup is registered on t.
func spawnServer(t *testing.T, opts Options, addrs serverAddrs) *Server {
	t.Helper()
	runed, _ := binaries(t)

	dir := t.TempDir()
	dataDir := dir + "/data"
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("harness: create data dir: %v", err)
	}

	s := &Server{
		GRPCAddr: addrs.grpc,
		HTTPAddr: addrs.http,
		DataDir:  dataDir,
		LogPath:  dir + "/runed.log",
		tls:      opts.TLS,
	}

	runefilePath := dir + "/runefile.toml"
	runefile := renderRunefile(opts, dataDir, s.GRPCAddr, s.HTTPAddr)
	if err := os.WriteFile(runefilePath, []byte(runefile), 0o644); err != nil {
		t.Fatalf("harness: write runefile: %v", err)
	}

	logFile, err := os.Create(s.LogPath)
	if err != nil {
		t.Fatalf("harness: create log file: %v", err)
	}
	s.logFile = logFile

	// The ingress subsystem defaults to :8080/:8443 in dev mode, which
	// is shared state the rest of the harness carefully avoids: a second
	// runed (or any unrelated process on 8080) makes the agent fail to
	// start and every test in the package fails at New(). Pin ingress to
	// OS-assigned loopback ports so instances stay isolated.
	cmd := exec.Command(runed, "--config", runefilePath, "--dev-mode",
		"--ingress-http-addr", addrs.ingressHTTP,
		"--ingress-https-addr", addrs.ingressHTTPS,
	)
	cmd.Dir = dir
	if err := s.run(cmd); err != nil {
		t.Fatalf("harness: start runed: %v", err)
	}
	t.Cleanup(func() {
		s.Stop()
		if t.Failed() {
			s.dumpLogTail(t)
		}
	})

	return s
}

// run starts cmd as the process of s, with its output going to the log file.
func (s *Server) run(cmd *exec.Cmd) error {
	// Hermetic environment: the user's shell may carry RUNE_*
	// overrides (RUNE_SERVER_GRPC_ADDRESS, RUNE_LOG_LEVEL, …) that
	// viper would silently honor over the generated runefile.
	cmd.Env = scrubRuneEnv(os.Environ())
	// Handing the file straight to the child avoids pipe-drain
	// goroutines entirely; the OS does the teeing.
	cmd.Stdout = s.logFile
	cmd.Stderr = s.logFile
	// Own process group so Stop can kill runed plus anything it spawned.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		s.logFile.Close()
		return err
	}
	s.cmd = cmd
	s.waitDone = make(chan struct{})
	go func() {
		s.waitErr = cmd.Wait()
		close(s.waitDone)
	}()
	return nil
}

// beforeRestart ends the name of the log from before KillAndRestart.
const beforeRestart = ".before"

// KillAndRestart kills runed without a warning, runs meanwhile, and starts
// runed again on the same data and addresses.
func (s *Server) KillAndRestart(t *testing.T, meanwhile func()) {
	t.Helper()
	_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	<-s.waitDone
	_ = s.logFile.Close()
	meanwhile()
	// A log of its own, as waitReady looks in it.
	if err := os.Rename(s.LogPath, s.LogPath+beforeRestart); err != nil {
		t.Fatalf("harness: %v", err)
	}
	logFile, err := os.Create(s.LogPath)
	if err != nil {
		t.Fatalf("harness: create log file: %v", err)
	}
	s.logFile = logFile
	cmd := exec.Command(s.cmd.Path, s.cmd.Args[1:]...)
	cmd.Dir = s.cmd.Dir
	if err := s.run(cmd); err != nil {
		t.Fatalf("harness: start runed again: %v", err)
	}
	if err := s.waitReady(readyTimeout()); err != nil {
		t.Fatalf("harness: runed not ready after a restart: %v", err)
	}
}

// readyTimeout honors RUNE_E2E_HEALTH_TIMEOUT_SECONDS (shared with the
// previous E2E setup) so slow CI runners can stretch the window.
func readyTimeout() time.Duration {
	if v, err := strconv.Atoi(os.Getenv("RUNE_E2E_HEALTH_TIMEOUT_SECONDS")); err == nil && v > 0 {
		return time.Duration(v) * time.Second
	}
	return defaultReadyTimeout
}

// waitReady polls the gRPC HealthService until it answers — stronger
// than a TCP probe because it proves the API layer is serving, not
// just that the socket is bound. It also waits for runed to log that its
// agent started: HTTP and ingress are bound after gRPC, so a runed that
// answers can still exit because one of those ports is taken. One lazy connection is reused across
// polls; gRPC redials it as the server comes up.
func (s *Server) waitReady(timeout time.Duration) error {
	creds := insecure.NewCredentials()
	if s.tls {
		// Readiness only: the tests that enable TLS verify the
		// certificate themselves.
		creds = credentials.NewTLS(&tls.Config{InsecureSkipVerify: true}) //nolint:gosec // readiness probe
	}
	conn, err := grpc.NewClient(s.GRPCAddr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return fmt.Errorf("create probe client: %w", err)
	}
	defer conn.Close()
	health := generated.NewHealthServiceClient(conn)

	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-s.waitDone:
			return fmt.Errorf("%w: %v", errExitedEarly, s.waitErr)
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, herr := health.GetHealth(ctx, &generated.GetHealthRequest{})
		cancel()
		// Unauthenticated still proves the server is up and serving;
		// the bootstrap token doesn't exist yet at this point.
		if herr == nil || status.Code(herr) == codes.Unauthenticated {
			if s.LogsContain(`"message":"Agent started"`) {
				return nil
			}
			herr = errors.New("the API answers but the agent has not started")
		}
		lastErr = herr
		time.Sleep(readyPollInterval)
	}
	return fmt.Errorf("timed out after %s waiting for %s (last error: %v)", timeout, s.GRPCAddr, lastErr)
}

// Stop terminates the server: SIGTERM to the process group, a grace
// period for clean badger shutdown, then SIGKILL. Idempotent.
func (s *Server) Stop() {
	if s.stopped || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	s.stopped = true

	pgid := -s.cmd.Process.Pid
	_ = syscall.Kill(pgid, syscall.SIGTERM)

	select {
	case <-s.waitDone:
	case <-time.After(shutdownGrace):
		_ = syscall.Kill(pgid, syscall.SIGKILL)
		<-s.waitDone
	}
	if s.logFile != nil {
		_ = s.logFile.Close()
	}
}

// Logs returns everything the server has written so far.
func (s *Server) Logs() (string, error) {
	b, err := os.ReadFile(s.LogPath)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// LogsContain reports whether the captured server log contains needle.
func (s *Server) LogsContain(needle string) bool {
	logs, err := s.Logs()
	return err == nil && strings.Contains(logs, needle)
}

// dumpLogTail prints the server's warnings and errors, then the end of its
// log, into the test output so a red CI run carries the server's side of the
// story. The tail covers only the last moments, and at debug level that is
// often long after the failure. Capped by bytes,
// not lines — the JSON formatter emits entries without newlines, so the
// whole log can be one enormous physical line.
func (s *Server) dumpLogTail(t *testing.T) {
	if _, err := os.Stat(s.LogPath + beforeRestart); err == nil {
		dumpLog(t, s.LogPath+beforeRestart)
	}
	dumpLog(t, s.LogPath)
}

func dumpLog(t *testing.T, path string) {
	const maxBytes = 16 * 1024
	b, err := os.ReadFile(path)
	if err != nil {
		t.Logf("harness: could not read server log: %v", err)
		return
	}
	logs := string(b)
	if problems := problemsIn(logs); problems != "" {
		t.Logf("harness: warnings and errors in runed log (%s):\n%s", path, problems)
	}
	tail := logs
	if len(tail) > maxBytes {
		tail = "…" + tail[len(tail)-maxBytes:]
	}
	t.Logf("harness: tail of runed log (%s):\n%s", path, tail)
}
