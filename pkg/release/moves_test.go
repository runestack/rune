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
