package types

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ValidateMountProjections refuses secret/configmap mount projections whose key
// or path would let a projected file land outside the mount directory. An
// absolute path, a `..` segment, or a NUL escapes once joined to the mount dir,
// and an empty key names no secret entry. The runners also confine their writes
// to the mount directory (stored services never reach this check), but refusing
// here turns the escape into a clear error at cast and create time.
func ValidateMountProjections(secretMounts []SecretMount, configMounts []ConfigmapMount) error {
	for _, m := range secretMounts {
		for _, it := range m.Items {
			if err := validateProjection("secretMount", m.Name, it.Key, it.Path); err != nil {
				return err
			}
		}
	}
	for _, m := range configMounts {
		for _, it := range m.Items {
			if err := validateProjection("configmapMount", m.Name, it.Key, it.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateProjection(kind, mountName, key, path string) error {
	if key == "" {
		return NewValidationError(fmt.Sprintf("%s %q: item key must not be empty", kind, mountName))
	}
	if err := refuseEscapingValue(kind, mountName, "key", key); err != nil {
		return err
	}
	// Path is optional: an empty path falls back to the key as the filename.
	if path != "" {
		if err := refuseEscapingValue(kind, mountName, "path", path); err != nil {
			return err
		}
	}
	return nil
}

// refuseEscapingValue rejects a key or path that would let a projected file
// leave the mount directory once joined and cleaned: a NUL byte, any ".."
// segment, or a value that resolves to the mount directory itself. A leading
// slash is accepted — filepath.Join treats it as relative to the mount dir, so
// it stayed inside on earlier releases, and the runners strip it the same way.
func refuseEscapingValue(kind, mountName, field, v string) error {
	if strings.ContainsRune(v, 0) {
		return NewValidationError(fmt.Sprintf("%s %q: %s must not contain a NUL byte", kind, mountName, field))
	}
	for _, seg := range strings.FieldsFunc(v, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return NewValidationError(fmt.Sprintf("%s %q: %s %q must not contain a \"..\" segment", kind, mountName, field, v))
		}
	}
	if filepath.Clean(strings.TrimLeft(v, "/\\")) == "." {
		return NewValidationError(fmt.Sprintf("%s %q: %s %q resolves to the mount directory itself", kind, mountName, field, v))
	}
	return nil
}
