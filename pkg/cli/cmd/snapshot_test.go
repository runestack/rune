package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

func TestPrintSnapshotNote(t *testing.T) {
	var out bytes.Buffer
	get := func(s *types.Snapshot, err error) func(string, string) (*types.Snapshot, error) {
		return func(namespace, name string) (*types.Snapshot, error) {
			require.Equal(t, "shop/nightly", namespace+"/"+name)
			return s, err
		}
	}
	printSnapshotNote(&out, get(nil, errors.New("not allowed")), "shop", "nightly")
	printSnapshotNote(&out, get(&types.Snapshot{}, nil), "shop", "nightly")
	require.Empty(t, out.String())
	printSnapshotNote(&out, get(&types.Snapshot{Message: "owners aren't kept"}, nil), "shop", "nightly")
	require.Contains(t, out.String(), "owners aren't kept")
}
