package types

import (
	"errors"
	"testing"
)

func TestCheckReservedLabels(t *testing.T) {
	cases := []struct {
		name     string
		stored   map[string]string
		incoming map[string]string
		refused  bool
	}{
		{"ordinary labels", nil, map[string]string{"team": "a", "runes": "x"}, false},
		{"new service with rune.io/ key", nil, map[string]string{"rune.io/role": "edge"}, true},
		{"new service with rune. key", nil, map[string]string{"rune.service.id": "x"}, true},
		{"stored reserved label kept as is", map[string]string{"rune.io/role": "edge"},
			map[string]string{"rune.io/role": "edge", "team": "b"}, false},
		{"stored reserved label changed", map[string]string{"rune.io/role": "edge"},
			map[string]string{"rune.io/role": "core"}, true},
		{"stored reserved label dropped", map[string]string{"rune.io/role": "edge"}, map[string]string{}, false},
	}
	for _, tc := range cases {
		err := CheckReservedLabels(tc.stored, tc.incoming)
		if got := err != nil; got != tc.refused {
			t.Errorf("%s: refused=%v, want %v (%v)", tc.name, got, tc.refused, err)
		}
		if err != nil && !errors.Is(err, ErrReservedLabel) {
			t.Errorf("%s: error does not match ErrReservedLabel", tc.name)
		}
	}
}
