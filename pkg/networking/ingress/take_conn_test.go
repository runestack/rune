package ingress

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/networking/acme"
)

// A connection that isn't the ingress's is handed over unread, on both
// listeners, and the rest are still served.
func TestServer_TakeConn(t *testing.T) {
	var take atomic.Bool
	sub, err := New(Config{
		Router:           NewRouter(),
		Challenges:       NewMemChallengeStore(),
		Certs:            NewCertLoader(acme.NewMemCertStore()),
		HTTPAddr:         "127.0.0.1:0",
		HTTPSAddr:        "127.0.0.1:0",
		UpstreamResolver: FuncResolver(func(string, string, int) (string, bool) { return "", false }),
		TakeConn: func(conn net.Conn) bool {
			taking := take.Load()
			if taking {
				go func() {
					buf := make([]byte, 3)
					n, _ := conn.Read(buf)
					_, _ = conn.Write(append([]byte("took "), buf[:n]...))
					_ = conn.Close()
				}()
			}
			return taking
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Stop(context.Background()) }()

	send := func(ln net.Listener, msg string) string {
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte(msg))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 12)
		n, _ := conn.Read(buf)
		return string(buf[:n])
	}
	if got := send(sub.httpLn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); got != "HTTP/1.1 404" {
		t.Errorf("a connection of the ingress's own got %q", got)
	}
	take.Store(true)
	for name, ln := range map[string]net.Listener{"http": sub.httpLn, "https": sub.httpsLn} {
		if got := send(ln, "raw"); got != "took raw" {
			t.Errorf("%s: a connection that was taken over got %q", name, got)
		}
	}
}
