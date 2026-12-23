package dataplane

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
)

// vipHost puts service VIPs on this node's loopback.
type vipHost interface {
	// holdRange keeps connections to VIPs that aren't there on this node.
	holdRange() error
	add(net.IP) error
	remove(net.IP)
}

// reconcileServicesFromStore registers VIP listeners for every
// non-deleted service in the store, and the policy alone for one still
// being torn down. Called at dataplane start.
func (s *Subsystem) reconcileServicesFromStore(ctx context.Context) error {
	if s.cfg.Store == nil {
		return nil
	}
	var services []types.Service
	if err := s.cfg.Store.ListAll(ctx, types.ResourceTypeService, &services); err != nil {
		return fmt.Errorf("list services: %w", err)
	}
	for i := range services {
		svc := services[i]
		if svc.Status == types.ServiceStatusDeleted {
			s.unregisterServiceDataplane(&svc)
			continue
		}
		if err := s.reconcileOneService(ctx, &svc, false); err != nil {
			s.log.Warn("Initial service dataplane reconcile failed",
				log.Str("namespace", svc.Namespace),
				log.Str("service", svc.Name),
				log.Err(err))
		}
	}
	return nil
}

func (s *Subsystem) runServiceWatch(ctx context.Context, initial <-chan store.WatchEvent) {
	defer s.svcWg.Done()
	ch := initial
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				// Channel closed — reconnect with backoff. Without the
				// backoff a persistent Watch failure spins this loop:
				// the closed ch keeps yielding ok=false immediately.
				newCh, err := s.watchServicesWithBackoff(ctx)
				if err != nil {
					return // ctx cancelled
				}
				ch = newCh
				continue
			}
			s.handleServiceWatchEvent(ctx, ev)
		}
	}
}

// watchServicesWithBackoff re-establishes the service Watch, retrying
// with capped exponential backoff. Returns an error only when ctx is
// cancelled — callers treat that as "stop the watch loop".
func (s *Subsystem) watchServicesWithBackoff(ctx context.Context) (<-chan store.WatchEvent, error) {
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for {
		ch, err := s.cfg.Store.Watch(ctx, types.ResourceTypeService, "")
		if err == nil {
			return ch, nil
		}
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.log.Warn("Service watch reconnect failed; retrying",
			log.Duration("backoff", backoff), log.Err(err))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (s *Subsystem) handleServiceWatchEvent(ctx context.Context, ev store.WatchEvent) {
	switch ev.Type {
	case store.WatchEventDeleted:
		// The update that set ServiceStatusDeleted already unregistered it.
		// Acting here could take down its replacement: the store emits after
		// it commits, so a fast recreate's event can arrive before this one,
		// and a rollback recreates a service with its old ID.
	case store.WatchEventCreated, store.WatchEventUpdated:
		svc, ok := ev.Resource.(*types.Service)
		if !ok || svc == nil {
			return
		}
		svc, live := s.currentService(ctx, svc)
		if !live {
			s.unregisterServiceDataplane(svc)
			return
		}
		if err := s.reconcileOneService(ctx, svc, true); err != nil {
			s.log.Warn("Service dataplane reconcile failed",
				log.Str("namespace", svc.Namespace),
				log.Str("service", svc.Name),
				log.Err(err))
		}
	}
}

// currentService returns an event's service as it is stored now, and whether
// it should still be served. The store emits after it commits, so an update
// made just before a delete can arrive once the service is gone, and nothing
// would undo registering it then.
func (s *Subsystem) currentService(ctx context.Context, svc *types.Service) (current *types.Service, live bool) {
	if s.cfg.Store == nil {
		return svc, svc.Status != types.ServiceStatusDeleted
	}
	// A service leaves the store once its cleanup has finished, whatever the
	// event's copy says is left.
	gone := *svc
	gone.Metadata = nil
	var stored types.Service
	err := s.cfg.Store.Get(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, &stored)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return &gone, false
	case err != nil:
		s.log.Warn("Failed to read a changed service; using the event's copy",
			log.Str("namespace", svc.Namespace),
			log.Str("service", svc.Name),
			log.Err(err))
		return svc, svc.Status != types.ServiceStatusDeleted
	case stored.ID != svc.ID:
		return &gone, false
	}
	return &stored, stored.Status != types.ServiceStatusDeleted
}

func (s *Subsystem) reconcileOneService(ctx context.Context, svc *types.Service, backfillStore bool) error {
	if svc == nil || svc.ID == "" {
		return nil
	}
	// Sync policy FIRST. It depends on neither VIP allocation nor
	// listeners, and everything below here can fail: a VIP that won't
	// resolve or won't bind must degrade availability, never
	// enforcement. Skipping this on the error paths left a service's
	// running instances egressing unpoliced.
	s.syncPolicy(svc)
	if len(svc.Ports) == 0 {
		// No ports means no VIP listener, including any it had before its
		// ports were removed. Policy stays: the service can still be the
		// *source* of egress-policied traffic — a worker with no inbound
		// ports is exactly the shape that carries egress rules and no
		// ingress.
		s.closeServiceVIP(svc.ID)
		return nil
	}
	if svc.Discovery != nil && svc.Discovery.VIP != "" {
		return s.registerServiceDataplane(svc)
	}

	// A watch event's service is shared with the store's other watchers.
	withVIP := *svc
	if svc.Discovery != nil {
		discovery := *svc.Discovery
		withVIP.Discovery = &discovery
	}
	if err := enrichServiceVIP(ctx, &withVIP, s.cfg.VIPResolver); err != nil {
		return err
	}
	if backfillStore && s.cfg.Store != nil {
		live, held, err := s.storeVIP(ctx, &withVIP)
		if err != nil {
			// The service is still there, so it keeps the VIP. Its next
			// update tries again.
			s.log.Warn("Failed to backfill discovery.vip on service row",
				log.Str("namespace", svc.Namespace),
				log.Str("service", svc.Name),
				log.Err(err))
		} else if !live {
			s.unregisterServiceDataplane(svc)
			if held {
				return nil
			}
			return s.cfg.VIPResolver.Release(svc.ID)
		}
	}
	return s.registerServiceDataplane(&withVIP)
}

// storeVIP records svc's VIP on its stored row and changes nothing else:
// svc can be older than the row. live is false if the service has since been
// deleted, is being deleted, or was replaced by another of the same name.
// held is true if its row has a VIP: a rollback can undo a delete, and the
// service then keeps that VIP.
func (s *Subsystem) storeVIP(ctx context.Context, svc *types.Service) (live, held bool, err error) {
	var stored types.Service
	err = s.cfg.Store.UpdateFunc(ctx, types.ResourceTypeService, svc.Namespace, svc.Name, &stored, func() error {
		ours := stored.ID == svc.ID
		live = ours && (stored.Metadata == nil || stored.Metadata.DeletionTimestamp == nil)
		held = ours && stored.Discovery != nil && stored.Discovery.VIP != ""
		if !live || held {
			return store.ErrSkipUpdate
		}
		if stored.Discovery == nil {
			stored.Discovery = &types.ServiceDiscovery{}
		}
		stored.Discovery.VIP = svc.Discovery.VIP
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return false, false, nil
	}
	return live, held, err
}

func (s *Subsystem) registerServiceDataplane(svc *types.Service) error {
	newVIP := ""
	if svc.Discovery != nil {
		newVIP = svc.Discovery.VIP
	}

	s.svcRegMu.Lock()
	oldVIP, wasRegistered := s.svcRegistered[svc.ID]
	if wasRegistered && oldVIP != newVIP {
		s.svcRegMu.Unlock()
		s.closeListeners(svc.ID, oldVIP)
		s.svcRegMu.Lock()
		delete(s.svcRegistered, svc.ID)
	}
	s.svcRegMu.Unlock()

	// The VIP's /32 must be on loopback before net.Listen on the VIP
	// address. This is also load-bearing for *delivery*: it is the only
	// thing that makes the host accept packets addressed to the VIP and
	// hand them to the local proxy. ip_nonlocal_bind only relaxes
	// bind(2) — it does not route inbound VIP traffic to the socket.
	// So a failed add means an unreachable service: fail loudly.
	needVIPAdd := !wasRegistered || oldVIP != newVIP
	if needVIPAdd && s.cfg.Mode == ModeProduction && newVIP != "" {
		ip := net.ParseIP(newVIP)
		if ip == nil {
			return fmt.Errorf("dataplane: invalid VIP %q for %s/%s", newVIP, svc.Namespace, svc.Name)
		}
		if err := s.vipHost.add(ip); err != nil {
			return fmt.Errorf("dataplane: add loopback VIP %s for %s/%s: %w", newVIP, svc.Namespace, svc.Name, err)
		}
	}

	if err := s.RegisterService(svc); err != nil {
		if needVIPAdd && newVIP != "" {
			s.vipHost.remove(net.ParseIP(newVIP))
		}
		return err
	}

	s.svcRegMu.Lock()
	s.svcRegistered[svc.ID] = newVIP
	s.svcRegMu.Unlock()
	return nil
}

func (s *Subsystem) teardownServiceVIPs() {
	s.svcRegMu.Lock()
	registered := s.svcRegistered
	s.svcRegistered = make(map[string]string)
	s.svcRegMu.Unlock()
	if s.cfg.Mode != ModeProduction {
		return
	}
	for _, vip := range registered {
		if vip != "" {
			s.vipHost.remove(net.ParseIP(vip))
		}
	}
}

func (s *Subsystem) unregisterServiceDataplane(svc *types.Service) {
	if svc == nil {
		return
	}
	s.closeServiceVIP(svc.ID)
	s.retirePolicy(svc)
}

// closeServiceVIP closes the service's listeners and takes its VIP off this
// node, if it has any. It keeps the service's policy.
func (s *Subsystem) closeServiceVIP(serviceID string) {
	s.svcRegMu.Lock()
	vip := s.svcRegistered[serviceID]
	delete(s.svcRegistered, serviceID)
	s.svcRegMu.Unlock()

	s.closeListeners(serviceID, vip)
}

// closeListeners closes the service's listeners, and takes its VIP off this
// node once their connections have drained.
func (s *Subsystem) closeListeners(serviceID, vip string) {
	s.proxy.Unregister(serviceID, func() {
		if vip != "" && s.cfg.Mode == ModeProduction {
			s.vipHost.remove(net.ParseIP(vip))
		}
	})
}
