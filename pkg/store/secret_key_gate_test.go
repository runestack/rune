package store

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/runestack/rune/pkg/types"
)

func TestSecretKeyGate_Warnings(t *testing.T) {
	var none *SecretKeyGate
	require.Empty(t, none.Warnings(), "a store without a gate")
	require.Empty(t, (&SecretKeyGate{}).Warnings(), "a gate nobody set")

	g := &SecretKeyGate{}
	g.Set(false, "no key is set; set one and restart runed")
	require.Equal(t, []types.Warning{{
		Code: "secrets-blocked", Error: true, Message: "no key is set; set one and restart runed",
	}}, g.Warnings(), "a reason in one sentence stays whole")
}
