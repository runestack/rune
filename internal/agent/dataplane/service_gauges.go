package dataplane

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/runestack/rune/pkg/types"
)

// serviceGauges publishes the per-service gauges that describe a service
// as it is now, and deletes them when it goes away.
//
// State arrives keyed by service ID; the series are labelled by name. A
// service recreated under the same name has a new ID, and endpoint events
// come on a different stream from service events, so the old ID's last
// events can arrive after the new one registers. Only the ID that owns a
// name may write or delete its series.
type serviceGauges struct {
	m *Metrics
	// endpointCount reports how many endpoints are cached for a service
	// ID; ok is false when none were ever recorded, or the record is gone.
	endpointCount func(serviceID string) (n int, ok bool)

	mu sync.Mutex
	// names and owners are inverses: an ID never changes its name, and
	// registering a name drops its previous owner from both. So an ID found
	// in names owns that name.
	names  map[string]types.NamespacedName // service ID -> name
	owners map[types.NamespacedName]string // name -> service ID
}

func newServiceGauges(m *Metrics, cache *Cache) *serviceGauges {
	return &serviceGauges{
		m: m,
		endpointCount: func(id string) (int, bool) {
			eps, ok := cache.Get(id)
			return len(eps), ok
		},
		names:  make(map[string]types.NamespacedName),
		owners: make(map[types.NamespacedName]string),
	}
}

// register makes serviceID the owner of name and publishes its gauges.
func (g *serviceGauges) register(serviceID string, name types.NamespacedName, policyRules int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if owner, ok := g.owners[name]; ok && owner != serviceID {
		g.releaseLocked(owner)
	}
	g.names[serviceID] = name
	g.owners[name] = serviceID

	g.m.PolicyRules.WithLabelValues(name.Name, name.Namespace).Set(float64(policyRules))
	g.m.PolicyLastSeq.WithLabelValues(name.Name, name.Namespace).Set(float64(time.Now().Unix()))
	// Endpoints can be recorded before the service is known.
	if n, ok := g.endpointCount(serviceID); ok {
		g.m.EndpointHealth.WithLabelValues(name.Name, name.Namespace).Set(float64(n))
	}
}

// release deletes serviceID's gauges. It does nothing if another service
// has taken the name.
func (g *serviceGauges) release(serviceID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.releaseLocked(serviceID)
}

func (g *serviceGauges) releaseLocked(serviceID string) {
	name, owns := g.names[serviceID]
	if !owns {
		return
	}
	delete(g.names, serviceID)
	delete(g.owners, name)
	labels := prometheus.Labels{"service": name.Name, "namespace": name.Namespace}
	for _, vec := range []*prometheus.GaugeVec{
		g.m.PolicyRules, g.m.PolicyLastSeq, g.m.EndpointHealth, g.m.ListenersOpen,
	} {
		vec.DeletePartialMatch(labels)
	}
}

// endpointsChanged republishes the cached endpoint count. It reads the
// cache rather than taking a count, so whichever of this and register runs
// last publishes the latest.
func (g *serviceGauges) endpointsChanged(serviceID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if name, owns := g.names[serviceID]; owns {
		n, _ := g.endpointCount(serviceID)
		g.m.EndpointHealth.WithLabelValues(name.Name, name.Namespace).Set(float64(n))
	}
}

func (g *serviceGauges) listenerOpened(serviceID, proto string) { g.addListener(serviceID, proto, 1) }
func (g *serviceGauges) listenerClosed(serviceID, proto string) { g.addListener(serviceID, proto, -1) }

// addListener can count in the gauge itself because a service registers
// before it opens its first listener.
func (g *serviceGauges) addListener(serviceID, proto string, delta float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if name, owns := g.names[serviceID]; owns {
		g.m.ListenersOpen.WithLabelValues(name.Name, name.Namespace, proto).Add(delta)
	}
}
