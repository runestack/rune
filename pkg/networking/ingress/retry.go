package ingress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// ErrUpstreamUnreachable wraps a failure to connect to the instance a request
// was given. Nothing of the request has been sent then, unless the transport
// had already sent it once on a pooled connection that turned out dead, which
// it does only for a request it judged safe to repeat.
var ErrUpstreamUnreachable = errors.New("instance unreachable")

// UpstreamRetrier is implemented by an UpstreamResolver that can name another
// instance when the one it named couldn't be reached.
type UpstreamRetrier interface {
	ResolveOther(failed string) (string, bool)
}

// dialBudget bounds all dials for one request together, so that a second try
// doesn't make the client wait twice as long. When another instance could
// follow, the first gets firstDial of it, so that an instance that doesn't
// answer at all leaves time for another. firstDial still covers Linux's second
// SYN repeat at 3 s, and what is left covers the second dial's first at 1 s.
const (
	dialBudget = 5 * time.Second
	firstDial  = 3500 * time.Millisecond
)

// dialScope travels with a request to the transport's dial, which runs apart
// from the request so that another request can use the connection.
type dialScope struct {
	req context.Context
	by  time.Time
}

type dialScopeKey struct{}

// retryOnce sends a request to another instance when the first couldn't be
// connected to. Usually nothing of the request was sent then, so even a POST
// may be repeated: a body can't be replayed, so the transport never sends one
// twice. A request without a body that the transport judged safe to repeat
// may already have reached an instance on a pooled connection that then died,
// and can reach two. The second try goes by the other instance's own name, so
// that the transport pools its connection under the instance it belongs to.
type retryOnce struct {
	next    http.RoundTripper
	other   func(failed string) (string, bool)
	rescued func(failed, other string)
}

func (r retryOnce) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	scope := dialScope{req: req.Context(), by: start.Add(dialBudget)}
	canRetry := false
	if r.other != nil {
		_, canRetry = r.other(req.URL.Host)
	}
	if canRetry {
		scope.by = start.Add(firstDial)
	}
	var body *heldBody
	first := req.Clone(context.WithValue(req.Context(), dialScopeKey{}, scope))
	if req.Body != nil && req.Body != http.NoBody {
		body = &heldBody{rc: req.Body}
		first.Body = body
	}
	resp, err := r.next.RoundTrip(first)
	if err == nil || !canRetry || !errors.Is(err, ErrUpstreamUnreachable) ||
		req.Context().Err() != nil {
		body.pass(true)
		return resp, err
	}
	host, ok := r.other(req.URL.Host)
	if !ok {
		body.pass(true)
		return nil, err
	}
	scope.by = start.Add(dialBudget)
	second := req.Clone(context.WithValue(req.Context(), dialScopeKey{}, scope))
	second.URL.Host = host
	if body != nil {
		body.pass(false) // the transport closed it for the failed try
		second.Body = body
	}
	resp, err = r.next.RoundTrip(second)
	if err == nil && r.rescued != nil {
		r.rescued(req.URL.Host, host)
	}
	return resp, err
}

// heldBody is a request body whose Close waits until it is known whether
// another try needs it. The transport closes the body even when it couldn't
// connect, and closing a server's request body drains it.
type heldBody struct {
	rc io.ReadCloser

	mu      sync.Mutex
	passing bool // closes go through
	asked   bool // a close was held back
	once    sync.Once
}

func (b *heldBody) Read(p []byte) (int, error) { return b.rc.Read(p) }

func (b *heldBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.passing {
		b.asked = true
		return nil
	}
	b.close()
	return nil
}

// pass lets closes through from now on. With honour, a close held back so far
// is done now; without, it is forgotten.
func (b *heldBody) pass(honour bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.passing = true
	if honour && b.asked {
		b.close()
	}
	b.asked = false
}

func (b *heldBody) close() { b.once.Do(func() { _ = b.rc.Close() }) }
