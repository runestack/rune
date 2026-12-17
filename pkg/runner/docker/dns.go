package docker

import (
	"context"
	"fmt"
	"slices"

	runetypes "github.com/runestack/rune/pkg/types"
)

// StaleSettings implements runner.SettingsChecker. Docker fixes a
// container's DNS servers when it is created, so one created without Rune's,
// or with an address Rune no longer serves, can never look up a service.
//
// Having any one current server is enough to look services up, if slowly when
// it isn't the first. Create gives a container all of them, so a new one
// always passes.
func (r *DockerRunner) StaleSettings(ctx context.Context, instance *runetypes.Instance) (string, error) {
	id := instance.ContainerID
	r.dnsMu.RLock()
	servers := r.dnsServers
	_, known := r.dnsOK[id]
	r.dnsMu.RUnlock()
	if len(servers) == 0 || id == "" || known {
		return "", nil
	}

	inspected, err := r.client.ContainerInspect(ctx, id)
	if err != nil {
		return "", fmt.Errorf("failed to inspect container: %w", err)
	}
	if inspected.ContainerJSONBase == nil || inspected.HostConfig == nil {
		return "", fmt.Errorf("container %s has no host config", id)
	}
	if !slices.ContainsFunc(inspected.HostConfig.DNS, func(s string) bool { return slices.Contains(servers, s) }) {
		return "container was created without Rune's DNS server, so it cannot look up services", nil
	}

	// It cannot change, so don't inspect this container again.
	r.dnsMu.Lock()
	if r.dnsOK == nil {
		r.dnsOK = map[string]struct{}{}
	}
	r.dnsOK[id] = struct{}{}
	r.dnsMu.Unlock()
	return "", nil
}

// forgetDNS drops what StaleSettings remembers about a removed container.
func (r *DockerRunner) forgetDNS(containerID string) {
	r.dnsMu.Lock()
	delete(r.dnsOK, containerID)
	r.dnsMu.Unlock()
}
