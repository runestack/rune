package client

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeValues_KeepsWholeNumbersAsIntegers(t *testing.T) {
	got, err := decodeValues(`{"limit":10485760,"ratio":0.5,"on":true,"none":null,"nested":{"ports":[8080,"9090"]}}`)
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{
		"limit": int64(10485760), "ratio": 0.5, "on": true, "none": nil,
		"nested": map[string]interface{}{"ports": []interface{}{int64(8080), "9090"}},
	}, got)

	_, err = decodeValues("{")
	require.Error(t, err)
}
