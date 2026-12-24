package ingress

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/networking/acme"
)

func TestServer_StopClosesIdleUpstreamConnections(t *testing.T) {
	closed := make(chan struct{}, 1)
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	upstream.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- struct{}{}
		}
	}
	upstream.Start()
	defer upstream.Close()

	router := NewRouter()
	router.Apply([]Route{{Host: "a.test", Service: "api", Namespace: "prod", Port: 80}})
	sub, err := New(Config{
		TakeConn:   takeNone,
		Router:     router,
		Challenges: NewMemChallengeStore(),
		Certs:      NewCertLoader(acme.NewMemCertStore()),
		HTTPAddr:   "127.0.0.1:0",
		UpstreamResolver: FuncResolver(func(string, string, int) (string, bool) {
			return upstream.Listener.Addr().String(), true
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "http://"+sub.httpLn.Addr().String()+"/", nil)
	req.Host = "a.test"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	if err := sub.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Error("the connection to the service is still open")
	}
}

type dialingResolver struct {
	target string
	dial   func(ctx context.Context, network, addr string) (net.Conn, error)
}

func (r dialingResolver) Resolve(string, string, int) (string, bool) { return r.target, true }
func (r dialingResolver) DialUpstream(ctx context.Context, network, addr string) (net.Conn, error) {
	return r.dial(ctx, network, addr)
}

// A resolver may name its targets in a way only its own dial understands.
func TestServer_DialsThroughTheResolver(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()
	var asked string
	router := NewRouter()
	router.Apply([]Route{{Host: "a.test", Service: "api", Namespace: "prod", Port: 80}})
	sub, err := New(Config{
		TakeConn:   takeNone,
		Router:     router,
		Challenges: NewMemChallengeStore(),
		Certs:      NewCertLoader(acme.NewMemCertStore()),
		HTTPAddr:   "127.0.0.1:0",
		UpstreamResolver: dialingResolver{target: "0a000007.80.svc-id.rune-ingress:3000",
			dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				asked = addr
				return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
			}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Stop(context.Background()) }()
	if sub.upstreams.Proxy != nil {
		t.Error("requests to services may go through a proxy from the environment")
	}
	req, _ := http.NewRequest("GET", "http://"+sub.httpLn.Addr().String()+"/", nil)
	req.Host = "a.test"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || asked != "0a000007.80.svc-id.rune-ingress:3000" {
		t.Fatalf("status %d, dialled %q", resp.StatusCode, asked)
	}
}

// A dial for a request the client gave up on ends with it.
func TestServer_DialEndsWithItsRequest(t *testing.T) {
	ended := make(chan struct{})
	router := NewRouter()
	router.Apply([]Route{{Host: "a.test", Service: "api", Namespace: "prod", Port: 80}})
	sub, err := New(Config{
		TakeConn:   takeNone,
		Router:     router,
		Challenges: NewMemChallengeStore(),
		Certs:      NewCertLoader(acme.NewMemCertStore()),
		HTTPAddr:   "127.0.0.1:0",
		UpstreamResolver: dialingResolver{target: "0a000007.80.svc-id.rune-ingress:3000",
			dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				<-ctx.Done()
				close(ended)
				return nil, ctx.Err()
			}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Stop(context.Background()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+sub.httpLn.Addr().String()+"/", nil)
	req.Host = "a.test"
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	select {
	case <-ended:
	case <-time.After(time.Second): // well before the dial's own limit
		t.Fatal("the dial went on after the client left")
	}
}
