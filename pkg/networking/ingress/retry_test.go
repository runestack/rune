package ingress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/networking/acme"
)

// instance is an upstream that records what it received.
type instance struct {
	name     string
	srv      *httptest.Server
	requests atomic.Int32
	mu       sync.Mutex
	bodies   [][32]byte
}

func newInstance(t *testing.T, name string) *instance {
	in := &instance{name: name}
	in.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		in.requests.Add(1)
		if r.Header.Get("Upgrade") == "echo" {
			upgradeEcho(w)
			return
		}
		body, _ := io.ReadAll(r.Body)
		in.mu.Lock()
		in.bodies = append(in.bodies, sha256.Sum256(body))
		in.mu.Unlock()
		w.Header().Set("X-Instance", name)
		_, _ = fmt.Fprintf(w, "%d", len(body))
	}))
	t.Cleanup(in.srv.Close)
	return in
}

func upgradeEcho(w http.ResponseWriter) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	_ = rw.Flush()
	line, _ := rw.ReadString('\n')
	_, _ = rw.WriteString(line)
	_ = rw.Flush()
}

// instances names upstreams the way the dataplane does: by a name only its own
// dial understands. A name without an instance refuses.
type instances struct {
	mu     sync.Mutex
	at     map[string]*instance
	first  string
	others map[string]string
	dials  []string
}

func (r *instances) Resolve(string, string, int) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.first, true
}

func (r *instances) ResolveOther(failed string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	other, ok := r.others[failed]
	return other, ok
}

func (r *instances) DialUpstream(ctx context.Context, network, name string) (net.Conn, error) {
	r.mu.Lock()
	r.dials = append(r.dials, name)
	in := r.at[name]
	r.mu.Unlock()
	if in == nil {
		return nil, fmt.Errorf("%w: %s refused", ErrUpstreamUnreachable, name)
	}
	return (&net.Dialer{}).DialContext(ctx, network, in.srv.Listener.Addr().String())
}

func (r *instances) set(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn()
}

func (r *instances) dialled() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.dials...)
}

func startIngress(t *testing.T, resolver UpstreamResolver) string {
	t.Helper()
	router := NewRouter()
	router.Apply([]Route{{Host: "a.test", Service: "api", Namespace: "prod", Port: 80}})
	sub, err := New(Config{
		TakeConn:         takeNone,
		Router:           router,
		Challenges:       NewMemChallengeStore(),
		Certs:            NewCertLoader(acme.NewMemCertStore()),
		HTTPAddr:         "127.0.0.1:0",
		UpstreamResolver: resolver,
	})
	require.NoError(t, err)
	require.NoError(t, sub.Start(context.Background()))
	t.Cleanup(func() { _ = sub.Stop(context.Background()) })
	return sub.httpLn.Addr().String()
}

func send(t *testing.T, addr, method string, body io.Reader) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+"/", body)
	require.NoError(t, err)
	req.Host = "a.test"
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp, string(got)
}

// refusedThenB has the request go to "a", which refuses, and then to "b".
func refusedThenB(t *testing.T) (*instances, *instance) {
	b := newInstance(t, "b")
	return &instances{
		at:     map[string]*instance{"b.rune-ingress:80": b},
		first:  "a.rune-ingress:80",
		others: map[string]string{"a.rune-ingress:80": "b.rune-ingress:80"},
	}, b
}

// The second instance gets the whole body once, whether its length is known
// or it comes in chunks.
func TestRetry_PassesTheWholeBody(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 4<<16) // 4 MiB
	for name, body := range map[string]func() io.Reader{
		"with a length": func() io.Reader { return bytes.NewReader(payload) },
		"chunked":       func() io.Reader { return struct{ io.Reader }{bytes.NewReader(payload)} },
	} {
		t.Run(name, func(t *testing.T) {
			resolver, b := refusedThenB(t)
			resp, got := send(t, startIngress(t, resolver), "POST", body())
			require.Equal(t, http.StatusOK, resp.StatusCode, got)
			assert.Equal(t, fmt.Sprint(len(payload)), got)
			assert.Equal(t, [][32]byte{sha256.Sum256(payload)}, b.bodies)
			assert.Equal(t, []string{"a.rune-ingress:80", "b.rune-ingress:80"}, resolver.dialled())
		})
	}
}

// The transport pools a connection under the name it dialled. A request for
// "a" must reach "a" once it serves again, not the connection to "b" that
// rescued an earlier one; and once "b" is withdrawn, nothing reaches it.
func TestRetry_PoolsUnderTheInstancesOwnName(t *testing.T) {
	resolver, b := refusedThenB(t)
	addr := startIngress(t, resolver)
	resp, _ := send(t, addr, "GET", nil)
	require.Equal(t, "b", resp.Header.Get("X-Instance"))

	a := newInstance(t, "a")
	resolver.set(func() { resolver.at["a.rune-ingress:80"] = a })
	for range 3 {
		resp, _ = send(t, addr, "GET", nil)
		assert.Equal(t, "a", resp.Header.Get("X-Instance"))
	}
	assert.EqualValues(t, 1, b.requests.Load(), "a request for a reached b")
}

// No other instance, or a second that refuses too: the client gets the first
// answer it would have got, after at most two dials.
func TestRetry_OnlyOnce(t *testing.T) {
	for name, others := range map[string]map[string]string{
		"no other instance": nil,
		"the other refuses": {"a.rune-ingress:80": "b.rune-ingress:80", "b.rune-ingress:80": "c.rune-ingress:80"},
	} {
		t.Run(name, func(t *testing.T) {
			resolver := &instances{first: "a.rune-ingress:80", others: others}
			resp, _ := send(t, startIngress(t, resolver), "POST", strings.NewReader("x"))
			assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
			want := []string{"a.rune-ingress:80"}
			if others != nil {
				want = append(want, "b.rune-ingress:80")
			}
			assert.Equal(t, want, resolver.dialled())
		})
	}
}

// An upgrade, such as a WebSocket, takes the same way.
func TestRetry_Upgrade(t *testing.T) {
	resolver, b := refusedThenB(t)
	conn, err := net.Dial("tcp", startIngress(t, resolver))
	require.NoError(t, err)
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: a.test\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	rd := bufio.NewReader(conn)
	resp, err := http.ReadResponse(rd, nil)
	require.NoError(t, err)
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	_, _ = io.WriteString(conn, "hello\n")
	line, err := rd.ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "hello\n", line)
	assert.EqualValues(t, 1, b.requests.Load())
}

// fakeTransport fails the first try the way http.Transport does when it can't
// connect: it closes the body and returns the error.
type fakeTransport struct {
	tries []*http.Request
	fail  int
	got   []byte
}

func (f *fakeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.tries = append(f.tries, req)
	if req.Body != nil {
		defer req.Body.Close()
	}
	if len(f.tries) <= f.fail {
		return nil, fmt.Errorf("%w: refused", ErrUpstreamUnreachable)
	}
	if req.Body != nil {
		f.got, _ = io.ReadAll(req.Body)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

type countedBody struct {
	io.Reader
	closes int
}

func (b *countedBody) Read(p []byte) (int, error) {
	if b.closes > 0 {
		return 0, errors.New("read after close")
	}
	return b.Reader.Read(p)
}

func (b *countedBody) Close() error { b.closes++; return nil }

func outgoing(ctx context.Context, body io.ReadCloser) *http.Request {
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://a.rune-ingress:80/", nil)
	req.Body = body
	return req
}

func otherThanA(failed string) (string, bool) {
	return "b.rune-ingress:80", failed == "a.rune-ingress:80"
}

// The body is closed once, after the try that used it; the first request is
// left as it was.
func TestRetryOnce_HoldsTheBody(t *testing.T) {
	for _, fail := range []int{0, 1} {
		body := &countedBody{Reader: strings.NewReader("payload")}
		next := &fakeTransport{fail: fail}
		req := outgoing(context.Background(), body)
		_, err := retryOnce{next: next, other: otherThanA}.RoundTrip(req)
		require.NoError(t, err)
		assert.Equal(t, "payload", string(next.got))
		assert.Equal(t, 1, body.closes, "fail %d", fail)
		assert.Equal(t, "a.rune-ingress:80", req.URL.Host)
		assert.Len(t, next.tries, fail+1)
	}
}

func TestRetryOnce_NoBodyStaysNone(t *testing.T) {
	next := &fakeTransport{fail: 1}
	_, err := retryOnce{next: next, other: otherThanA}.RoundTrip(outgoing(context.Background(), nil))
	require.NoError(t, err)
	require.Len(t, next.tries, 2)
	assert.Nil(t, next.tries[1].Body)
	assert.Equal(t, "b.rune-ingress:80", next.tries[1].URL.Host)
}

// Not when the client has left, and not for other errors.
func TestRetryOnce_OnlyForAnUnreachableInstanceWhileTheClientWaits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	next := &fakeTransport{fail: 1}
	_, err := retryOnce{next: next, other: otherThanA}.RoundTrip(outgoing(ctx, nil))
	assert.ErrorIs(t, err, ErrUpstreamUnreachable)
	assert.Len(t, next.tries, 1)

	other := errors.New("reset by peer")
	tries := 0
	_, err = retryOnce{next: roundTripFunc(func(*http.Request) (*http.Response, error) { tries++; return nil, other }), other: otherThanA}.
		RoundTrip(outgoing(context.Background(), nil))
	assert.ErrorIs(t, err, other)
	assert.Equal(t, 1, tries, "repeated after another error")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Both dials together keep to one limit, so the client doesn't wait twice as
// long; the first leaves time for the second.
func TestRetry_DialsShareOneDeadline(t *testing.T) {
	var deadlines []time.Time
	resolver := &instances{first: "a.rune-ingress:80", others: map[string]string{"a.rune-ingress:80": "b.rune-ingress:80"}}
	dialer := dialingResolverWithOther{instances: resolver, seen: func(ctx context.Context) {
		d, _ := ctx.Deadline()
		deadlines = append(deadlines, d)
	}}
	send(t, startIngress(t, dialer), "GET", nil)
	require.Len(t, deadlines, 2)
	assert.Equal(t, dialBudget-firstDial, deadlines[1].Sub(deadlines[0]))
	assert.WithinDuration(t, time.Now().Add(firstDial), deadlines[0], time.Second)
}

type dialingResolverWithOther struct {
	*instances
	seen func(context.Context)
}

func (d dialingResolverWithOther) DialUpstream(ctx context.Context, network, name string) (net.Conn, error) {
	d.seen(ctx)
	return d.instances.DialUpstream(ctx, network, name)
}

// An instance that doesn't answer at all, such as one on a node that is gone,
// leaves time for another.
func TestRetry_AfterAnInstanceThatDoesNotAnswer(t *testing.T) {
	resolver, b := refusedThenB(t)
	silent := dialingResolverWithOther{instances: resolver, seen: func(ctx context.Context) {
		if _, ok := ctx.Deadline(); ok && len(resolver.dialled()) == 0 {
			<-ctx.Done() // the first dial hangs until its share of the time is up
		}
	}}
	start := time.Now()
	resp, _ := send(t, startIngress(t, silent), "GET", nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.EqualValues(t, 1, b.requests.Load())
	assert.Less(t, time.Since(start), dialBudget)
}

// With no other instance to follow, the one dial gets the whole limit, as it
// did before.
func TestRetry_WholeBudgetWithoutAnother(t *testing.T) {
	var deadlines []time.Time
	resolver := &instances{first: "a.rune-ingress:80"}
	dialer := dialingResolverWithOther{instances: resolver, seen: func(ctx context.Context) {
		d, _ := ctx.Deadline()
		deadlines = append(deadlines, d)
	}}
	send(t, startIngress(t, dialer), "GET", nil)
	require.Len(t, deadlines, 1)
	assert.WithinDuration(t, time.Now().Add(dialBudget), deadlines[0], time.Second)
}
