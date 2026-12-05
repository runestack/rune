package types

import (
	"errors"
	"fmt"
	"strings"
)

// ReservedLabelPrefix is the label namespace Rune keeps for itself, which
// covers both "rune." and "rune.io/" keys. Labels are meant to carry
// identity and policy (service selectors), so a client must not set keys
// the server will rely on.
const ReservedLabelPrefix = "rune."

// ErrReservedLabel is what a write gets for adding or changing a label
// under ReservedLabelPrefix.
var ErrReservedLabel = errors.New("label prefix is reserved for rune")

// CheckReservedLabels refuses labels under ReservedLabelPrefix that incoming
// adds or changes relative to stored (nil for a new service). A reserved
// label a stored service already carries is left alone, so an unrelated
// update to it keeps working.
func CheckReservedLabels(stored, incoming map[string]string) error {
	for k, v := range incoming {
		if !strings.HasPrefix(k, ReservedLabelPrefix) {
			continue
		}
		if old, ok := stored[k]; ok && old == v {
			continue
		}
		return fmt.Errorf("%w: label %q (keys starting %q are set by rune, not by clients)", ErrReservedLabel, k, ReservedLabelPrefix)
	}
	return nil
}
