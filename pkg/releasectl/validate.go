package releasectl

import (
	"errors"
	"fmt"
	"sort"
)

// ErrInvalidPayload marks a cast payload that fails validation.
var ErrInvalidPayload = errors.New("invalid cast payload")

// ValidatePayloads checks the services a cast carries before anything is
// planned. Each is validated as it would be written: a copy with the
// server-owned fields cleared, so a client value for one of those is dropped
// on write rather than refused here.
func ValidatePayloads(p Payloads) error {
	keys := make([]string, 0, len(p.Services))
	for k := range p.Services {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		svc := p.Services[key]
		if svc == nil {
			continue
		}
		// No castfile key sets it, admission does not check it, and it
		// carries a user, capabilities and syscalls.
		if svc.Process != nil {
			return fmt.Errorf("%w %s: process cannot be set through a cast", ErrInvalidPayload, key)
		}
		written := deepCopy(svc)
		if written == nil {
			return fmt.Errorf("%w %s: copy failed", ErrInvalidPayload, key)
		}
		sanitizeServerFields(written)
		if err := written.Validate(); err != nil {
			return fmt.Errorf("%w %s: %v", ErrInvalidPayload, key, err)
		}
	}
	return nil
}
