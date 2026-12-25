package releasectl

import (
	"errors"
	"fmt"
	"sort"

	"github.com/runestack/rune/pkg/types"
)

// ErrInvalidPayload marks a cast payload that fails validation.
var ErrInvalidPayload = errors.New("invalid cast payload")

// ValidatePayloads checks the services a cast carries before anything is
// planned. Each is validated as it would be written: a copy with the
// server-owned fields cleared, so a client value for one of those is dropped
// on write rather than refused here. For a rollback, see
// types.Service.ValidateRestored.
func ValidatePayloads(p Payloads, rollback bool) error {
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
		// See types.ErrProcessNotAdmitted before relaxing this.
		if err := types.CheckClientProcess(svc); err != nil {
			return fmt.Errorf("%w %s: %v", ErrInvalidPayload, key, err)
		}
		written := deepCopy(svc)
		if written == nil {
			return fmt.Errorf("%w %s: copy failed", ErrInvalidPayload, key)
		}
		sanitizeServerFields(written)
		validate := written.Validate
		if rollback {
			validate = written.ValidateRestored
		}
		if err := validate(); err != nil {
			return fmt.Errorf("%w %s: %v", ErrInvalidPayload, key, err)
		}
	}
	return nil
}
