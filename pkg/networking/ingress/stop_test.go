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
