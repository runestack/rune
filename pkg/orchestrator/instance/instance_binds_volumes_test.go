package instance

import (
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
)

// The controller binds volumes exactly when the binder has a node: the
// same identity resolveVolumeMount binds to.
func TestBindsVolumes(t *testing.T) {
	ic := NewController(store.NewTestStore(), manager.NewTestRunnerManager(nil), log.NewLogger())
	if ic.BindsVolumes() {
		t.Fatal("binds with no node identity")
	}
	ic.SetEndpointPublisher(nil, "node-a")
	if !ic.BindsVolumes() {
		t.Fatal("does not bind with a node identity")
	}
}
