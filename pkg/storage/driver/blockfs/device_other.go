//go:build !linux

package blockfs

func withDevice(_ string, op func() error) error { return op() }

func mountedOrHeld(string) (bool, error) { return false, nil }

// CheckUnused is Linux-only; elsewhere nothing mounts a block device.
func CheckUnused(string) error { return nil }
