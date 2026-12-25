package cmd

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
)

// A cast of a service whose instance waits before its replacement sees no
// crash, and says why it waits instead.
func TestShowPauses(t *testing.T) {
	stored := map[string]*types.Service{
		"prod/web": {Name: "web", Namespace: "prod", StatusReason: types.ServiceReasonRestartBackoff,
			StatusMessage: "web-0 keeps failing: its container exited with code 4; it is replaced at 2026-01-01T10:00:00Z"},
		"prod/api": {Name: "api", Namespace: "prod", StatusReason: types.ServiceReasonUnknown, StatusMessage: "trying again"},
	}
	get := func(ns, name string) (*types.Service, error) {
		if svc := stored[ns+"/"+name]; svc != nil {
			return svc, nil
		}
		return nil, errors.New("not found")
	}
	cast := map[string]*types.Service{}
	for _, name := range []string{"web", "api", "gone"} {
		cast["prod/"+name] = &types.Service{Name: name, Namespace: "prod"}
	}
	var out strings.Builder
	showPauses(get, cast, func(print func(io.Writer)) { print(&out) })
	assert.Equal(t, "  ✗ web: web-0 keeps failing: its container exited with code 4; it is replaced at 2026-01-01T10:00:00Z\n",
		stripANSI(out.String()))
}

// Only a cast that waited for its services and timed out has a pause to show.
func TestCastWaited(t *testing.T) {
	assert.True(t, castWaited(castError{client.ErrCastTimeout}))
	assert.True(t, castWaited(errors.New("release verify: service api entered Failed")))
	assert.False(t, castWaited(client.ErrPlanChanged))
	assert.False(t, castWaited(errors.New("permission denied")))
	assert.False(t, castWaited(nil))
}
