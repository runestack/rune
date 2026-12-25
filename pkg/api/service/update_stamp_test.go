package service

import (
	"testing"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
)

// Generation says the service changed; TemplateGeneration says its containers
// must be replaced, which a forced update asks for without any change.
func TestStampUpdate(t *testing.T) {
	s := &ServiceService{logger: log.NewTestLogger()}
	for name, tc := range map[string]struct {
		change           func(*types.Service)
		force            bool
		wantGen, wantTpl int64
	}{
		"nothing changed":         {func(*types.Service) {}, false, 5, 3},
		"nothing changed, forced": {func(*types.Service) {}, true, 6, 6},
		"scale":                   {func(svc *types.Service) { svc.Scale = 4 }, false, 6, 3},
		"scale, forced":           {func(svc *types.Service) { svc.Scale = 4 }, true, 6, 6},
		"image":                   {func(svc *types.Service) { svc.Image = "web:2" }, false, 6, 6},
	} {
		t.Run(name, func(t *testing.T) {
			stored := types.Service{Name: "web", Namespace: "default", Image: "web:1", Scale: 1}
			next := stored
			next.Metadata = &types.ServiceMetadata{Generation: 5, TemplateGeneration: 3}
			tc.change(&next)
			s.stampUpdate(&stored, &next, tc.force)
			require.Equal(t, tc.wantGen, next.Metadata.Generation)
			require.Equal(t, tc.wantTpl, next.Metadata.TemplateGeneration)
		})
	}
}

func TestCarryStoredState_KeepsTheCertificateState(t *testing.T) {
	cert := &types.IngressCertStatus{State: types.IngressCertIssued}
	stored := &types.Service{ID: "web-id", Name: "web", Namespace: "default", IngressCert: cert}
	next := &types.Service{Name: "web", Namespace: "default"}
	require.NoError(t, carryStoredState(stored, next, "web-id", &types.Service{ID: "web-id"}))
	require.Equal(t, cert, next.IngressCert)
}
