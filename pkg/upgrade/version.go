package upgrade

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// ParseVersion parses a release tag or stamped version ("v0.0.1-dev.150").
// Prerelease identifiers compare numerically under semver, so
// dev.150 > dev.16 — a naive string compare gets that wrong, which is why
// this package never compares version strings directly. A from-source build
// stamps "dev" (pkg/version), which does not parse; callers must handle
// that by requiring an explicit target rather than guessing.
func ParseVersion(s string) (*semver.Version, error) {
	v, err := semver.NewVersion(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("unparseable version %q: %w", s, err)
	}
	return v, nil
}

// CompareVersions returns -1/0/1 for a<b, a==b, a>b.
func CompareVersions(a, b string) (int, error) {
	av, err := ParseVersion(a)
	if err != nil {
		return 0, err
	}
	bv, err := ParseVersion(b)
	if err != nil {
		return 0, err
	}
	return av.Compare(bv), nil
}

// sinceTag is what `git describe` adds to the last release's tag in a build
// from source.
var sinceTag = regexp.MustCompile(`(-[0-9]+-g[0-9a-f]+)?(-dirty)?$`)

// IsOlder reports whether going from installed to target is a downgrade. A
// build from source counts as newer than the release it was built on and older
// than the next one; plain semver would put it after every later dev.N.
func IsOlder(target, installed string) (bool, error) {
	base := sinceTag.ReplaceAllString(installed, "")
	cmp, err := CompareVersions(target, base)
	if err != nil {
		return false, err
	}
	return cmp < 0 || (cmp == 0 && base != installed && target != installed), nil
}
