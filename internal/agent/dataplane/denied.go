package dataplane

import (
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/policy"
)

const (
	deniedLogEvery = time.Minute
	deniedLogMax   = 20
)

// deniedLog limits a listener's warnings to one per source and reason a
// minute. Sources can be forged, so it also limits how many sources get one.
type deniedLog struct {
	mu    sync.Mutex
	since time.Time
	seen  map[string]struct{}
	full  bool // said so this minute
}

// allow reports whether to log a refusal, and whether to say that further
// sources aren't logged.
func (d *deniedLog) allow(key string, now time.Time) (ok, full bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil || now.Sub(d.since) >= deniedLogEvery {
		d.since, d.seen, d.full = now, map[string]struct{}{}, false
	}
	if _, seen := d.seen[key]; seen {
		return false, false
	}
	if len(d.seen) >= deniedLogMax {
		full, d.full = !d.full, true
		return false, full
	}
	d.seen[key] = struct{}{}
	return true, false
}

// recordDenied counts a refused connection or datagram. The metric has all of
// them, the log only the first from each source.
func (l *listener) recordDenied(res policy.Result, src net.IP, proto string) {
	deniedBy := l.deniedBy(res)
	l.metrics.incTotal(l.service, proto, "policy_denied")
	l.metrics.incPolicyDrop(l.service, deniedBy, string(res.Direction), string(res.Reason))
	write := l.log.Debug
	ok, full := l.denied.allow(src.String()+" "+string(res.Reason), time.Now())
	if ok {
		write = l.log.Warn
	}
	if full {
		l.log.Warn("more refused sources not logged for now; rune_policy_drops_total counts them all",
			log.Str("service", l.service.Name),
			log.Str("namespace", l.service.Namespace),
			log.Int("port", l.servicePort),
			log.Str("protocol", proto),
		)
	}
	fields := []log.Field{
		log.Str("service_id", l.serviceID),
		log.Str("service", l.service.Name),
		log.Str("namespace", l.service.Namespace),
		log.Str("direction", string(res.Direction)),
		log.Str("denied_by", deniedBy),
		log.Str("src", src.String()),
		log.Int("port", l.servicePort),
		log.Str("protocol", proto),
		log.Str("reason", string(res.Reason)),
	}
	msg := "dropped by network policy"
	switch res.Reason {
	case policy.ReasonDeniedOriginUnknown:
		// No advice to add a rule: the caller may well be on this node, and the
		// rule would shut out the service's other callers.
		msg = "refused a caller: can't tell whether it is on this node"
		fields = append(fields, log.Err(res.Err))
	case policy.ReasonDeniedOutsideNode:
		// Containers count as outside too if the node's default route goes
		// through one of them.
		msg = "refused a caller that may be on another machine"
		fields = append(fields, log.Str("hint", "to allow it, give the service an ingress rule with \"cidr: "+src.String()+
			"/32\" and one for everyone else who uses it (public visitors and programs on the node come from cluster_cidr); from then on, only callers its ingress rules list get in"))
	}
	if o := res.OtherNamespace; o.Name != "" {
		fields = append(fields, log.Str("hint", fmt.Sprintf(
			"the policy names service %q without a namespace, which means its own; to allow this one as well, add {service: %s, namespace: %s}",
			o.Name, o.Name, o.Namespace)))
	}
	write(msg, fields...)
}
