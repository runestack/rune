package release

import (
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestMoves(t *testing.T) {
	change := func(action Action, kind types.ResourceType, ns, name string) PlannedChange {
		return PlannedChange{Ref: types.OwnerRef{ResourceType: kind, Namespace: ns, Name: name}, Action: action}
	}
	old := change(ActionPrune, types.ResourceTypeVolume, "prod", "data")
	moved := []string{"volume data: prod → default"}
	for name, tc := range map[string]struct {
		other         PlannedChange
		fromFile, not []string
	}{
		"created":          {change(ActionCreate, types.ResourceTypeVolume, "default", "data"), moved, moved},
		"adopted":          {change(ActionAdopt, types.ResourceTypeVolume, "default", "data"), moved, moved},
		"in both before":   {change(ActionUpdate, types.ResourceTypeVolume, "default", "data"), nil, moved},
		"only a reference": {change(ActionReference, types.ResourceTypeVolume, "default", "data"), nil, nil},
		"another name":     {change(ActionCreate, types.ResourceTypeVolume, "default", "logs"), nil, nil},
		"another kind":     {change(ActionCreate, types.ResourceTypeService, "default", "data"), nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			plan := &Plan{Changes: []PlannedChange{tc.other, old}}
			require.Equal(t, tc.fromFile, plan.Moves(true))
			require.Equal(t, tc.not, plan.Moves(false))

			for _, fileNamespaces := range []bool{true, false} {
				spec := ReleaseSpec{FileNamespaces: fileNamespaces}
				if len(plan.Moves(fileNamespaces)) > 0 {
					require.ErrorIs(t, spec.refuseMoves(plan), ErrMoves)
				} else {
					require.NoError(t, spec.refuseMoves(plan))
				}
				spec.Move = true
				require.NoError(t, spec.refuseMoves(plan))
			}
		})
	}
}

func TestMoves_FromTwoNamespaces(t *testing.T) {
	change := func(action Action, ns string) PlannedChange {
		return PlannedChange{Ref: types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: ns, Name: "data"}, Action: action}
	}
	plan := &Plan{Changes: []PlannedChange{change(ActionCreate, "default"), change(ActionPrune, "prod"), change(ActionPrune, "staging")}}
	require.Equal(t, []string{"volume data: prod → default", "volume data: staging → default"}, plan.Moves(true))

	for _, spec := range []ReleaseSpec{{Move: true}, {FileNamespaces: true}} {
		spec.NoteMoves(plan)
		require.Empty(t, plan.Changes[0].Notes)
	}
	(&ReleaseSpec{}).NoteMoves(plan)
	require.Equal(t, []string{"this would move it here from prod and staging, which is refused without --move " +
		"(rune has that since v0.0.1-dev.154)"}, plan.Changes[0].Notes)
	require.Empty(t, plan.Changes[1].Notes)

	inBoth := &Plan{Changes: []PlannedChange{change(ActionUpdate, "default"), change(ActionPrune, "prod")}}
	(&ReleaseSpec{}).NoteMoves(inBoth)
	require.Len(t, inBoth.Changes[0].Notes, 1)
}
