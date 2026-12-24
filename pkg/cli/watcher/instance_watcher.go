package watcher

import (
	"context"
	"fmt"
	"strings"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/cli/utils"
)

// InstanceWatcher defines the interface for watching instances
type InstanceWatcher interface {
	WatchInstances(ctx context.Context, namespace, serviceId, labelSelector, fieldSelector string) <-chan client.InstanceWatchEvent
}

// InstanceWatcherAdapter adapts the InstanceWatcher interface to ResourceToWatch
type InstanceWatcherAdapter struct {
	InstanceWatcher
}

// Watch implements the ResourceToWatch interface
func (a InstanceWatcherAdapter) Watch(ctx context.Context, namespace, labelSelector, fieldSelector string) (<-chan WatchEvent, error) {
	// Parse any service filter from fieldSelector
	serviceID := ""
	fieldSelectorMap, err := utils.ParseSelector(fieldSelector)
	if err == nil {
		if svc, exists := fieldSelectorMap["service"]; exists {
			serviceID = svc
			// Remove from field selector to avoid double filtering
			delete(fieldSelectorMap, "service")
			// Rebuild field selector string
			var pairs []string
			for k, v := range fieldSelectorMap {
				pairs = append(pairs, fmt.Sprintf("%s=%s", k, v))
			}
			fieldSelector = strings.Join(pairs, ",")
		}
	}

	instCh := a.WatchInstances(ctx, namespace, serviceID, labelSelector, fieldSelector)

	// Create a new channel and adapt the events
	eventCh := make(chan WatchEvent)
	go func() {
		defer close(eventCh)

		for event := range instCh {
			select {
			case eventCh <- WatchEvent{Resource: event.Instance, EventType: event.EventType, Error: event.Error}:
			case <-ctx.Done():
				return
			}
		}
	}()

	return eventCh, nil
}
