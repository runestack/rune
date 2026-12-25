package client

import (
	"testing"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/release"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// The server compares what comes back with its own plan, so a cast must return
// the one it was shown unchanged.
func TestSpecToProto_ReturnsTheShownPlan(t *testing.T) {
	shown := &generated.Plan{Release: "app", Namespace: "prod", Revision: 7, CreatedAt: "2026-12-17T04:00:00Z"}
	for n := range generated.Action_name {
		if n != 0 {
			shown.Changes = append(shown.Changes, &generated.PlannedChange{
				Ref:    &generated.OwnerRef{ResourceType: "service", Namespace: "prod", Name: "web"},
				Action: generated.Action(n),
				Owner:  "prod/other",

				EndsKeep: []*generated.OwnerRef{{ResourceType: "volume", Namespace: "prod", Name: "data-web-0"}},
			})
		}
	}
	got := specToProto(release.ReleaseSpec{Expected: protoToPlan(shown).Expected()}).ExpectedPlan
	require.True(t, proto.Equal(shown, got), "sent %v\nwant %v", got, shown)
	require.Nil(t, specToProto(release.ReleaseSpec{}).ExpectedPlan)
	require.False(t, specToProto(release.ReleaseSpec{}).EndKeep)
	require.True(t, specToProto(release.ReleaseSpec{EndKeep: true}).EndKeep)

	require.False(t, specToProto(release.ReleaseSpec{FileNamespaces: true}).Move)
	require.False(t, specToProto(release.ReleaseSpec{Move: true}).FileNamespaces)
	both := specToProto(release.ReleaseSpec{Move: true, FileNamespaces: true})
	require.True(t, both.Move && both.FileNamespaces)
}

// A cast tells crashes of the old version from its own by these.
func TestProtoToPlan_KeepsTheVersionsItReplaces(t *testing.T) {
	plan := protoToPlan(&generated.Plan{Changes: []*generated.PlannedChange{
		{Replaces: &generated.ServiceVersion{TemplateGeneration: 7, UpdatedAt: "2026-01-02T03:04:05Z"}},
		{Replaces: &generated.ServiceVersion{}},
		{},
	}})
	require.Equal(t, &ServiceVersion{TemplateGeneration: 7, UpdatedAt: "2026-01-02T03:04:05Z"}, plan.Changes[0].Replaces)
	require.Equal(t, &ServiceVersion{}, plan.Changes[1].Replaces, "a new service")
	require.Nil(t, plan.Changes[2].Replaces, "the server doesn't say")
}
