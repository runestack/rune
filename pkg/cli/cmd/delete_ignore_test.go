package cmd

import (
	"errors"
	"fmt"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/stretchr/testify/assert"
)

// --ignore-not-found passes only the server's NotFound. A server failure
// whose text says "not found", as a corrupt Badger read's does, must fail.
func TestDeleteOptions_IgnoresOnlyNotFound(t *testing.T) {
	missing := fmt.Errorf("service %w: default/web", client.ErrNotFound)
	failed := errors.New("failed to delete service: read service default/web for deletion: file with ID: 3 not found (code 13)")

	opts := &deleteOptions{ignoreNotFound: true}
	assert.True(t, opts.ignores(missing))
	assert.False(t, opts.ignores(failed))
	assert.False(t, (&deleteOptions{}).ignores(missing), "without the flag")
}
