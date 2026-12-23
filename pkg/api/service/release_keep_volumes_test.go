package service

import (
	"context"
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The CLI prints the message of this code as it is.
func TestDeleteRelease_KeepVolumesRefusal(t *testing.T) {
	ctx := context.Background()
	st := store.NewTestStore()
	s := NewReleaseService(releasectl.NewController(orchestrator.NewFakeOrchestrator(), st, log.NewTestLogger()), st, log.NewTestLogger())
	_, err := s.Cast(ctx, webCastRequest(t, false))
	require.NoError(t, err)
	require.NoError(t, st.Create(ctx, types.ResourceTypeVolume, "default", "data-web-0",
		&types.Volume{Name: "data-web-0", Namespace: "default", OwnerService: "default/web", ReclaimPolicy: types.ReclaimPolicyDelete}))
	_, err = s.DeleteRelease(ctx, &generated.DeleteReleaseRequest{Namespace: "default", Name: "app", KeepVolumes: true})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Regexp(t, "^this command deleted nothing: (?s).*detach data-web-0 -n default$", status.Convert(err).Message())
}
