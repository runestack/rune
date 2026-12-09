package cmd

import (
	"errors"
	"testing"
)

// The `rune delete <name>` shorthand stops at a volume that exists but
// was not deleted, instead of trying it as a storage class.
func TestIsVolumeDeleteRefusal(t *testing.T) {
	for msg, want := range map[string]bool{
		"failed precondition: delete: volume ns/v is in use by instance ns/a (Running) on node n1":                                                true,
		"failed to delete volume: delete: volume ns/v changed while deleting; retry (code 10)":                                                    true,
		"failed to delete volume: delete: volume ns/v is marked Released and unmounted but its row remains; run the delete again: boom (code 13)": true,
		"resource not found: volume not found: ns/v":                                                                                              false,
		"permission denied: volume delete":                                                                                                        false,
	} {
		if got := isVolumeDeleteRefusal(errors.New(msg)); got != want {
			t.Errorf("%q: got %v, want %v", msg, got, want)
		}
	}
}
