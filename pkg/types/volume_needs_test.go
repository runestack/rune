package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestService_NeedsVolume(t *testing.T) {
	v := &Volume{Name: "data-db-1", Namespace: "prod"}
	claim := func(ns, name, volume string) *Service {
		return &Service{Name: name, Namespace: ns, Volumes: []VolumeMount{{Name: "d", Claim: &VolumeClaim{Name: volume}}}}
	}
	template := func(ns, name string) *Service {
		return &Service{Name: name, Namespace: ns, Volumes: []VolumeMount{{Name: "data", ClaimTemplate: &VolumeClaimTemplate{}}}}
	}
	require.True(t, claim("prod", "web", "data-db-1").NeedsVolume(v))
	require.True(t, claim("other", "web", "prod/data-db-1").NeedsVolume(v))
	require.False(t, claim("other", "web", "data-db-1").NeedsVolume(v))
	require.False(t, claim("prod", "web", "data-db-0").NeedsVolume(v))
	require.True(t, template("prod", "db").NeedsVolume(v), "it has no replica now")
	require.False(t, template("other", "db").NeedsVolume(v))
	require.False(t, template("prod", "web").NeedsVolume(v))

	now := time.Now()
	gone := claim("prod", "web", "data-db-1")
	gone.Metadata = &ServiceMetadata{DeletionTimestamp: &now}
	require.False(t, gone.NeedsVolume(v))
}
