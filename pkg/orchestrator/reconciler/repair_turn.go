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
	// once its old instance is gone. Some are slow to serve; some never do.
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
	// replacing is set until the holder has its new instance. It may look
	// like it is serving until then.
	replacing bool
	until     time.Time
	// notBefore holds the services whose last repair failed.
	notBefore map[string]time.Time
	waiting   map[string]struct{}
	// held is why each service's stale instances haven't been replaced, by
	// instance ID, as last logged.
	held map[string]map[string]string
}

// takeRepairTurn returns why service may not replace a stale instance now, or
// "" if it may. It is reconciled again when its turn may have come. A service
// that has its turn keeps it until it serves: its other instances may be what
// the first replacement is waiting for.
func (r *Reconciler) takeRepairTurn(ctx context.Context, service *types.Service) (wait string) {
	t := &r.repairs
	key := serviceKey(service)
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.holder != "" && (t.replacing || !r.isServing(ctx, t.holder)) {
		if t.holder != key && now.Before(t.until) {
			r.waitForTurn(key)
			// The same for every holder, so that it is logged only once.
			return "waiting for other services to be repaired"
		}
		if now.Before(t.until) {
			t.take(service, now)
			return ""
		}
		r.logger.Warn("Service is still not serving after its repair; continuing with the others",
			log.Str("service", t.holder))
		t.postpone(t.holder, now)
	}
	t.holder = ""
	if now.Before(t.notBefore[key]) {
		return "its last repair failed, so the next one has to wait"
	}
	delete(t.notBefore, key)
	t.take(service, now)
	return ""
}

// take needs t.mu. Draining can take an hour, so it comes on top of the limit.
func (t *repairTurn) take(service *types.Service, now time.Time) {
	t.holder, t.replacing = serviceKey(service), true
	t.until = now.Add(service.DrainWindow() + repairTurnLimit)
}

// tornDown starts the limit, now that service's old instance is gone.
func (t *repairTurn) tornDown(service *types.Service) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.holder == serviceKey(service) {
		t.until = time.Now().Add(repairTurnLimit)
	}
}

// endRepairTurn ends service's turn if it serves again. Others find out for
// themselves; this is for when nobody waits, as a failure long after the
// repair has nothing to do with it.
func (r *Reconciler) endRepairTurn(ctx context.Context, service *types.Service) {
	t := &r.repairs
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.holder == serviceKey(service) && !t.replacing && r.isServing(ctx, t.holder) {
		t.holder = ""
	}
}

func serviceKey(service *types.Service) string {
	return service.Namespace + "/" + service.Name
}

// forget drops what is kept about a service that is gone.
func (t *repairTurn) forget(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.notBefore, key)
	delete(t.held, key)
}

// replaced ends the part of service's turn in which it replaces an instance.
// If that wasn't possible, the turn is over. It may have run out meanwhile and
// be another service's by now.
func (t *repairTurn) replaced(service *types.Service, ok bool) {
	key := serviceKey(service)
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

// pickStale is takeStale, and logs what holds the others back.
func (r *Reconciler) pickStale(service *types.Service, views []instanceView, createsBlocked bool) *instanceView {
	var stale []*instanceView
	for i := range views {
		if views[i].Class == instancectl.CompatStale {
			stale = append(stale, &views[i])
		}
	}
	pick, why := takeStale(views), "not all other instances of its service are serving"
	if createsBlocked {
		pick, why = nil, "its service's dependencies are not ready"
	}
	if pick == nil {
		for _, v := range stale {
			why := why
			if v.Terminating {
				why = "its teardown has not finished"
			}
			r.logHeldBack(service, v.Instance, v.Reason+"; "+why)
		}
	}
	return pick
}

// logHeldBack says once why an instance that should be replaced isn't. It
// runs, and looks healthy, so nothing else would show it. An empty why means
// nothing holds it back.
func (r *Reconciler) logHeldBack(service *types.Service, inst *types.Instance, why string) {
	t := &r.repairs
	t.mu.Lock()
	defer t.mu.Unlock()
	key := serviceKey(service)
	if t.held[key][inst.ID] == why {
		return
	}
	if why == "" {
		delete(t.held[key], inst.ID)
		return
	}
	if t.held == nil {
		t.held = map[string]map[string]string{}
	}
	if t.held[key] == nil {
		t.held[key] = map[string]string{}
	}
	t.held[key][inst.ID] = why
	r.logger.Warn("Instance should be replaced, but not now",
		log.Str("service", service.Name), log.Str("namespace", service.Namespace),
		log.Str("instance", inst.Name), log.Str("reason", why))
}
