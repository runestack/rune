package releasectl

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrReleaseBusy is returned when a cast or uninstall of the same release is
// already running. Match it with errors.Is; the error itself is a *BusyError.
var ErrReleaseBusy = errors.New("release busy")

// BusyError says what holds the release, so a CI retry knows what it waits on.
type BusyError struct {
	Namespace, Name string
	Op              string // "cast" or "uninstall"
	Revision        int
	Started         time.Time
}

func (e *BusyError) Error() string {
	what := "another cast"
	if e.Op == opUninstall {
		what = "an uninstall"
	}
	// Revision is 0 only for the moment before the holder has read the record.
	detail := fmt.Sprintf("started %s ago", time.Since(e.Started).Round(time.Second))
	if e.Revision > 0 {
		detail = fmt.Sprintf("revision %d, %s", e.Revision, detail)
	}
	return fmt.Sprintf("%s of %s/%s is in progress (%s); retry when it finishes", what, e.Namespace, e.Name, detail)
}

func (e *BusyError) Is(target error) bool { return target == ErrReleaseBusy }

const (
	opCast      = "cast"
	opUninstall = "uninstall"
)

// releaseLocks lets one cast or uninstall run per release at a time.
//
// It is in-process: this holds because each runed runs one Controller over an
// embedded single-process store. If Rune ever runs more than one control-plane
// process, this lock is no longer enough, and the revision check in
// records.Save is what still holds.
type releaseLocks struct {
	mu   sync.Mutex
	held map[string]*releaseHold
}

type releaseHold struct {
	BusyError
	expires time.Time
}

// acquire takes the release's lock until expires, or fails with a
// *BusyError. A hold past its expiry is taken over: its holder ignored its
// context, and must not lock the release until runed restarts. The returned
// release func is safe to call after a takeover; it frees only its own hold.
func (l *releaseLocks) acquire(namespace, name, op string, ttl time.Duration) (*releaseHold, func(), error) {
	key := namespace + "/" + name
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if cur, ok := l.held[key]; ok && now.Before(cur.expires) {
		busy := cur.BusyError
		return nil, nil, &busy
	}
	if l.held == nil {
		l.held = map[string]*releaseHold{}
	}
	h := &releaseHold{
		BusyError: BusyError{Namespace: namespace, Name: name, Op: op, Started: now},
		expires:   now.Add(ttl),
	}
	l.held[key] = h
	return h, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.held[key] == h {
			delete(l.held, key)
		}
	}, nil
}

// setRevision records which revision the holder is working on, once known.
func (l *releaseLocks) setRevision(h *releaseHold, revision int) {
	l.mu.Lock()
	h.Revision = revision
	l.mu.Unlock()
}
