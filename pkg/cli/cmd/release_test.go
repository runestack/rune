package cmd

import (
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/stretchr/testify/require"
)

func TestCancelledMessage(t *testing.T) {
	for want, done := range map[string]client.CancelledCast{
		"It had changed nothing yet.":   {Revision: 3, Unrecorded: true},
		"Its changes were rolled back.": {Revision: 3, RolledBack: true},
		"What it had already applied stays. Cast again, or remove the release with `rune release delete app -n shop --yes`.": {Revision: 3},
	} {
		require.Equal(t, "Cancelled revision 3 of shop/app. "+want, cancelledMessage("shop", "app", &done))
	}
}
