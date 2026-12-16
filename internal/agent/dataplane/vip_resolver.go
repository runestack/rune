package dataplane

import (
	"context"
	"fmt"
	"net"

	"github.com/runestack/rune/pkg/types"
)

// VIPResolver resolves the stable cluster VIP for a service ID.
type VIPResolver interface {
	VIPForService(ctx context.Context, serviceID string) (net.IP, error)
	// ReleaseVIP gives back the VIP of a service that is gone.
	ReleaseVIP(serviceID string) error
}

// FuncVIPResolver adapts functions to VIPResolver. Release may be nil.
type FuncVIPResolver struct {
	Fn      func(ctx context.Context, serviceID string) (net.IP, error)
	Release func(serviceID string) error
}

func (f FuncVIPResolver) VIPForService(ctx context.Context, serviceID string) (net.IP, error) {
	if f.Fn == nil {
		return nil, fmt.Errorf("dataplane: nil VIP resolver")
	}
	return f.Fn(ctx, serviceID)
}

func (f FuncVIPResolver) ReleaseVIP(serviceID string) error {
	if f.Release == nil {
		return nil
	}
	return f.Release(serviceID)
}

// enrichServiceVIP ensures svc.Discovery.VIP is set, consulting the
// allocator when the store row is missing it (legacy drift).
func enrichServiceVIP(ctx context.Context, svc *types.Service, vip VIPResolver) error {
	if svc == nil || svc.ID == "" {
		return nil
	}
	if svc.Discovery != nil && svc.Discovery.VIP != "" {
		return nil
	}
	if vip == nil {
		return fmt.Errorf("dataplane: service %s/%s has no VIP and no resolver configured", svc.Namespace, svc.Name)
	}
	ip, err := vip.VIPForService(ctx, svc.ID)
	if err != nil {
		return fmt.Errorf("dataplane: resolve VIP for %s: %w", svc.ID, err)
	}
	if ip == nil {
		return fmt.Errorf("dataplane: nil VIP for service %s", svc.ID)
	}
	if svc.Discovery == nil {
		svc.Discovery = &types.ServiceDiscovery{}
	}
	svc.Discovery.VIP = ip.String()
	return nil
}
