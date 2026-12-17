package reconciler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/log"
	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

const (
	// repairTurnLimit is how long a service may hold up the others' repairs
	// while it isn't serving. Some are slow to become ready; some never do.
	repairTurnLimit = 3 * time.Minute
	// repairRetryDelay is how long a service whose repair failed is left
	// alone, so that each attempt doesn't cost it another instance.
	repairRetryDelay = 10 * time.Minute
	// repairPoll is how often waiting services look whether it's their turn.
	repairPoll = 5 * time.Second
)

// repairTurn lets one service at a time replace its stale instances. They
// tend to come all at once, such as every container on a node where Docker
// started late, and a replacement gets no extra copy. Repaired in parallel,
// every service with a single replica would be down together.
//
// It is kept in memory: a restart of runed forgets who was being repaired,
// which can overlap two repairs once.
type repairTurn struct {
	mu     sync.Mutex
	holder string // namespace/name, or "" if nobody's
	// replacing is set while the holder's old instance is being torn down,
	// when it may still look like it is serving.
	replacing bool
	until     time.Time
	// notBefore holds the services whose last repair failed.
	notBefore map[string]time.Time
	waiting   map[string]struct{}
	// held is why each stale instance hasn't been replaced, as last logged.
	held map[string]string
}

// takeRepairTurn returns why service may not replace a stale instance now, or
// "" if it may. It is reconciled again when its turn may have come. A service
// that has its turn keeps it until it serves: its other instances may be what
// the first replacement is waiting for.
func (r *Reconciler) takeRepairTurn(ctx context.Context, service *types.Service) (wait string) {
	t := &r.repairs
	key := service.Namespace + "/" + service.Name
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.holder != "" && (t.replacing || !r.isServing(ctx, t.holder)) {
		if now.Before(t.until) {
			if t.holder == key {
				t.replacing = true
				return ""
			}
			r.waitForTurn(key)
			return "another service is being repaired"
		}
		r.logger.Warn("Service is still not serving after its repair; continuing with the others",
			log.Str("service", t.holder), log.Duration("waited", repairTurnLimit))
		t.postpone(t.holder, now)
	}
	t.holder = ""
	if now.Before(t.notBefore[key]) {
		return "its last repair failed, so the next one has to wait"
	}
	delete(t.notBefore, key)
	t.holder, t.replacing, t.until = key, true, now.Add(repairTurnLimit)
	return ""
}

// replaced ends the part of service's turn in which it replaces an instance.
// A failed one ends the turn.
func (t *repairTurn) replaced(service *types.Service, ok bool) {
	key := service.Namespace + "/" + service.Name
	t.mu.Lock()
	defer t.mu.Unlock()
	if !ok {
		t.postpone(key, time.Now())
	}
	if t.holder == key {
		t.replacing = false
		if !ok {
			t.holder = ""
		}
	}
}

// postpone needs t.mu.
func (t *repairTurn) postpone(key string, now time.Time) {
	if t.notBefore == nil {
		t.notBefore = map[string]time.Time{}
	}
	t.notBefore[key] = now.Add(repairRetryDelay)
}

// waitForTurn reconciles service again soon. One timer serves everyone who
// waits, however often each is reconciled meanwhile. It needs r.repairs.mu.
func (r *Reconciler) waitForTurn(key string) {
	t := &r.repairs
	if len(t.waiting) == 0 {
		t.waiting = map[string]struct{}{}
		time.AfterFunc(repairPoll, func() {
			t.mu.Lock()
			waiting := t.waiting
			t.waiting = nil
			t.mu.Unlock()
			for key := range waiting {
				r.queue.Add(key)
			}
		})
	}
	t.waiting[key] = struct{}{}
}

// isServing reports whether the service has all its instances serving, or
// has none to wait for.
func (r *Reconciler) isServing(ctx context.Context, key string) bool {
	namespace, name, _ := strings.Cut(key, "/")
	var service types.Service
	err := r.store.Get(ctx, types.ResourceTypeService, namespace, name, &service)
	if errors.Is(err, store.ErrNotFound) {
		return true
	}
	if err != nil {
		return false
	}
	if service.Metadata != nil && service.Metadata.DeletionTimestamp != nil {
		return true
	}
	var instances []types.Instance
	if err := r.store.List(ctx, types.ResourceTypeInstance, namespace, &instances); err != nil {
		return false
	}
	serving, minReady, now := 0, service.ResolveUpdateParams().MinReady, time.Now()
	for i := range instances {
		if instances[i].ServiceName != name {
			continue
		}
		v := newInstanceView(&instances[i], instancectl.CompatOK, minReady, now)
		if v.serving() {
			serving++
		}
	}
	return serving >= service.Scale
}

// logHeldBack says once why an instance that should be replaced isn't. It
// runs, and looks healthy, so nothing else would show it. An empty why means
// nothing holds it back.
func (r *Reconciler) logHeldBack(service *types.Service, inst *types.Instance, why string) {
	t := &r.repairs
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held[inst.ID] == why {
		return
	}
	if why == "" {
		delete(t.held, inst.ID)
		return
	}
	if t.held == nil {
		t.held = map[string]string{}
	}
	t.held[inst.ID] = why
	r.logger.Warn("Instance should be replaced, but not now",
		log.Str("service", service.Name), log.Str("namespace", service.Namespace),
		log.Str("instance", inst.Name), log.Str("reason", why))
}
