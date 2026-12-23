package release

import (
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestAgreedTo(t *testing.T) {
	plan := func(revision int, kept ...string) *Plan {
		ch := PlannedChange{Ref: types.OwnerRef{Name: "db"}, Action: ActionUpdate}
		for _, name := range kept {
			ch.EndsKeep = append(ch.EndsKeep, types.OwnerRef{Namespace: "default", Name: name})
		}
		return &Plan{Revision: revision, Changes: []PlannedChange{ch}}
	}
	for name, tc := range map[string]struct {
		spec ReleaseSpec
		plan *Plan
		want error
	}{
		"nothing to agree to":          {ReleaseSpec{}, plan(1), nil},
		"nobody was asked":             {ReleaseSpec{}, plan(1, "a"), ErrEndsKeep},
		"any":                          {ReleaseSpec{EndKeep: true}, plan(1, "a"), nil},
		"the plan shown":               {ReleaseSpec{Expected: plan(1, "a")}, plan(1, "a"), nil},
		"one more is kept now":         {ReleaseSpec{Expected: plan(1, "a")}, plan(1, "a", "b"), ErrEndsKeep},
		"none was shown":               {ReleaseSpec{Expected: plan(1)}, plan(1, "a"), ErrEndsKeep},
		"no longer kept":               {ReleaseSpec{Expected: plan(1, "a")}, plan(1), ErrPlanChanged},
		"another plan":                 {ReleaseSpec{Expected: plan(1, "a")}, plan(2, "a"), ErrPlanChanged},
		"another plan, any marks":      {ReleaseSpec{Expected: plan(1), EndKeep: true}, plan(2, "a"), ErrPlanChanged},
		"another plan, and more marks": {ReleaseSpec{Expected: plan(1)}, plan(2, "a"), ErrPlanChanged},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, tc.spec.agreedTo(tc.plan), tc.want)
		})
	}
}
