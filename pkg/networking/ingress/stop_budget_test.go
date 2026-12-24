package ingress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/acme"
)

// stoppingIngress serves a.test from upstream, on HTTP and HTTPS.
func stoppingIngress(t *testing.T, upstream http.Handler) (*Subsystem, *log.TestLogger) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	// Ends requests still held, should the test fail before it lets them go.
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	router := NewRouter()
	router.Apply([]Route{{Host: "a.test", Service: "api", Namespace: "prod", Port: 80}})
	logger := log.NewTestLogger()
	certs := acme.NewMemCertStore()
	crt, key := generateSelfSignedCert(t, "a.test")
	require.NoError(t, certs.Set(context.Background(), "a.test", crt, key))
	sub, err := New(Config{
		TakeConn:   takeNone,
		Router:     router,
		Challenges: NewMemChallengeStore(),
		Certs:      NewCertLoader(certs),
		HTTPAddr:   "127.0.0.1:0",
		HTTPSAddr:  "127.0.0.1:0",
		UpstreamResolver: FuncResolver(func(string, string, int) (string, bool) {
			return srv.Listener.Addr().String(), true
		}),
		Logger: logger,
	})
	require.NoError(t, err)
	require.NoError(t, sub.Start(context.Background()))
	t.Cleanup(func() { _ = sub.Stop(context.Background()) })
	return sub, logger
}

// held answers once release closes, and says on asked when a request arrives.
// On /cut it closes the connection without an answer instead, as the dataplane
// does when its time is up. It echoes on an upgraded connection.
func held(asked chan<- struct{}, release <-chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "echo" {
			echo(w)
			return
		}
		asked <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		if r.URL.Path == "/cut" {
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = io.WriteString(w, "late")
	})
}

func echo(w http.ResponseWriter) {
	w.Header().Set("Connection", "Upgrade")
	w.Header().Set("Upgrade", "echo")
	w.WriteHeader(http.StatusSwitchingProtocols)
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = io.Copy(conn, rw)
}

type answer struct {
	resp *http.Response
	err  error
}

func ask(sub *Subsystem, path string, header ...string) <-chan answer {
	got := make(chan answer, 1)
	go func() {
		req, _ := http.NewRequest("GET", "http://"+sub.HTTPAddr()+path, nil)
		req.Host = "a.test"
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		got <- answer{resp, err}
	}()
	return got
}

// within receives from ch, failing the test rather than hanging it.
func within[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
		panic("unreachable")
	}
}

// askTLS is ask over HTTPS, as HTTP/2.
func askTLS(sub *Subsystem, path string) <-chan answer {
	got := make(chan answer, 1)
	go func() {
		req, _ := http.NewRequest("GET", "https://"+sub.HTTPSAddr()+path, nil)
		req.Host = "a.test"
		client := &http.Client{Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{ServerName: "a.test", InsecureSkipVerify: true}, //nolint:gosec // a test's own certificate
			ForceAttemptHTTP2: true,
		}}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
		got <- answer{resp, err}
	}()
	return got
}

func stillRunning(t *testing.T, logger *log.TestLogger) []log.TestEntry {
	t.Helper()
	var found []log.TestEntry
	for _, e := range logger.GetEntries() {
		if strings.Contains(e.Message, "requests still running") {
			found = append(found, e)
		}
	}
	return found
}

// A request that outlasts the whole budget doesn't hold up the stop: the
// ingress waits for half, says once what it left running, on HTTP and HTTPS,
// and leaves the rest of the time to the dataplane. The ingress doesn't end
// the request itself.
func TestStop_LeavesTheDataplaneHalf(t *testing.T) {
	asked, release := make(chan struct{}, 4), make(chan struct{})
	sub, logger := stoppingIngress(t, held(asked, release))
	// Asking to upgrade without being switched is an ordinary request.
	got, cut, notSwitched := ask(sub, "/"), ask(sub, "/cut"), ask(sub, "/", "Upgrade", "h2c")
	secure := askTLS(sub, "/")
	for range 4 {
		within(t, asked)
	}
	rawRequest(t, sub, "GET / HTTP/1.1\r\nHost: a.test\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n", http.StatusSwitchingProtocols)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	require.NoError(t, sub.Stop(ctx))
	took := time.Since(start)
	assert.GreaterOrEqual(t, took, 900*time.Millisecond)
	assert.Less(t, took, 1900*time.Millisecond, "waited for all that was left")

	logged := stillRunning(t, logger)
	require.Len(t, logged, 1)
	assert.Contains(t, logged[0].Fields, log.Int("requests", 4), "upgrades aren't requests still running")

	<-ctx.Done()
	select {
	case a := <-got:
		t.Fatalf("the ingress ended the request itself: %v", a.err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for _, ch := range []<-chan answer{got, notSwitched, secure} {
		a := within(t, ch)
		require.NoError(t, a.err)
		assert.Equal(t, http.StatusOK, a.resp.StatusCode)
		if ch == secure {
			assert.Equal(t, 2, a.resp.ProtoMajor, "not HTTP/2")
		}
	}
	a := within(t, cut)
	require.NoError(t, a.err)
	assert.Equal(t, http.StatusBadGateway, a.resp.StatusCode)
	for _, e := range logger.GetEntries() {
		assert.False(t, e.Level == log.WarnLevel && e.Message == "ingress proxy error",
			"a request left running was logged again when it ended")
	}
}

// While a request finishes, neither listener takes new connections, and the
// request gets its answer, telling the client not to reuse the connection.
func TestStop_FinishesARunningRequest(t *testing.T) {
	asked, release := make(chan struct{}, 1), make(chan struct{})
	sub, logger := stoppingIngress(t, held(asked, release))
	got := ask(sub, "/")
	within(t, asked)

	stopped := make(chan struct{})
	go func() { _ = sub.Stop(context.Background()); close(stopped) }()
	for _, addr := range []string{sub.HTTPAddr(), sub.HTTPSAddr()} {
		require.Eventually(t, func() bool {
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err == nil {
				_ = c.Close()
			}
			return err != nil
		}, 2*time.Second, 10*time.Millisecond, "still accepting on %s", addr)
	}
	select {
	case <-stopped:
		t.Fatal("stopped before the request finished")
	default:
	}

	close(release)
	a := within(t, got)
	require.NoError(t, a.err)
	assert.Equal(t, http.StatusOK, a.resp.StatusCode)
	assert.True(t, a.resp.Close, "the connection was offered for reuse")
	within(t, stopped)
	assert.Empty(t, stillRunning(t, logger))
}

// A connection kept for reuse, one that hasn't sent a request yet, or an
// upgraded one, isn't waited for. The idle one is closed; the upgraded one is
// left to the dataplane.
func TestStop_DoesNotWaitForIdleOrUpgraded(t *testing.T) {
	sub, logger := stoppingIngress(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "echo" {
			echo(w)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	idle := rawRequest(t, sub, "GET / HTTP/1.1\r\nHost: a.test\r\n\r\n", http.StatusOK)
	upgraded := rawRequest(t, sub, "GET / HTTP/1.1\r\nHost: a.test\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n", http.StatusSwitchingProtocols)
	silent, err := net.Dial("tcp", sub.HTTPAddr())
	require.NoError(t, err)
	defer silent.Close()
	time.Sleep(100 * time.Millisecond) // accepted by the server

	start := time.Now()
	require.NoError(t, sub.Stop(context.Background()))
	assert.Less(t, time.Since(start), time.Second)
	assert.Empty(t, stillRunning(t, logger))

	_ = idle.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = idle.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF, "the idle connection was left open")

	_ = upgraded.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = upgraded.Write([]byte("hi"))
	require.NoError(t, err)
	echo := make([]byte, 2)
	_, err = io.ReadFull(upgraded, echo)
	require.NoError(t, err, "the upgraded connection was cut")
	assert.Equal(t, "hi", string(echo))
}

// rawRequest sends req on a new connection and reads the answer's head, so
// that the connection stays as the answer leaves it.
func rawRequest(t *testing.T, sub *Subsystem, req string, want int) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", sub.HTTPAddr())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = io.WriteString(conn, req)
	require.NoError(t, err)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode)
	if want == http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	require.Zero(t, br.Buffered())
	return conn
}

// A client reading a large answer slowly isn't cut by the ingress when it reads
// on past the ingress's share of the stop. (Through the dataplane, it is cut
// if the answer hasn't left the instance when the dataplane's time is up.)
func TestStop_SlowReaderGetsTheWholeAnswer(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789abcdef"), 1<<19) // 8 MiB
	sub, _ := stoppingIngress(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(big)
	}))
	conn, err := net.Dial("tcp", sub.HTTPAddr())
	require.NoError(t, err)
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: a.test\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	stopped := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = sub.Stop(ctx)
		close(stopped)
	}()
	var got bytes.Buffer
	chunk := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(chunk)
		got.Write(chunk[:n])
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	assert.True(t, bytes.Equal(big, got.Bytes()), "got %d of %d bytes", got.Len(), len(big))
	within(t, stopped)
}

// twoInstances refuses a.inst once refuse closes, then hangs on b.inst until
// its dial is cancelled.
type twoInstances struct {
	firstAt  chan struct{}
	refuse   <-chan struct{}
	secondAt chan time.Time
	ended    chan error
}

func (r *twoInstances) Resolve(string, string, int) (string, bool) { return "a.inst:80", true }

func (r *twoInstances) ResolveOther(failed string) (string, bool) {
	return "b.inst:80", failed == "a.inst:80"
}

func (r *twoInstances) DialUpstream(ctx context.Context, _, name string) (net.Conn, error) {
	if name == "a.inst:80" {
		r.firstAt <- struct{}{}
		<-r.refuse
		return nil, fmt.Errorf("%w: refused", ErrUpstreamUnreachable)
	}
	r.secondAt <- time.Now()
	<-ctx.Done()
	r.ended <- ctx.Err()
	return nil, ctx.Err()
}

// A second try that starts as the ingress stops ends with the ingress's share
// of the stop, not with the time a dial may take.
func TestStop_EndsASecondTryWithItsShare(t *testing.T) {
	refuse := make(chan struct{})
	resolver := &twoInstances{firstAt: make(chan struct{}, 1), refuse: refuse,
		secondAt: make(chan time.Time, 1), ended: make(chan error, 1)}
	router := NewRouter()
	router.Apply([]Route{{Host: "a.test", Service: "api", Namespace: "prod", Port: 80}})
	sub, err := New(Config{
		TakeConn:         takeNone,
		Router:           router,
		Challenges:       NewMemChallengeStore(),
		Certs:            NewCertLoader(acme.NewMemCertStore()),
		HTTPAddr:         "127.0.0.1:0",
		UpstreamResolver: resolver,
		Logger:           log.NewTestLogger(),
	})
	require.NoError(t, err)
	require.NoError(t, sub.Start(context.Background()))
	t.Cleanup(func() { _ = sub.Stop(context.Background()) })
	got := ask(sub, "/")
	within(t, resolver.firstAt)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	stopped := make(chan struct{})
	go func() { _ = sub.Stop(ctx); close(stopped) }()
	close(refuse)
	require.WithinDuration(t, start, within(t, resolver.secondAt), 500*time.Millisecond)

	select {
	case err := <-resolver.ended:
		assert.ErrorIs(t, err, context.Canceled)
		assert.Less(t, time.Since(start), 1500*time.Millisecond, "the second try outlasted the ingress's share")
	case <-time.After(3 * time.Second):
		t.Fatal("the second try went on after the ingress stopped")
	}
	a := within(t, got)
	require.NoError(t, a.err)
	assert.Equal(t, http.StatusBadGateway, a.resp.StatusCode)
	within(t, stopped)

	// Once stopped, the ingress doesn't even start a dial.
	_, err = sub.upstreams.DialContext(context.Background(), "tcp", "b.inst:80")
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-resolver.secondAt:
		t.Fatal("dialled after the stop")
	default:
	}
}
