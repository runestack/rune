package client

import (
	"context"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

type lockReasonSecretSvc struct {
	generated.SecretServiceClient
	resp *generated.ListSecretsResponse
}

func (s lockReasonSecretSvc) ListSecrets(context.Context, *generated.ListSecretsRequest, ...grpc.CallOption) (*generated.ListSecretsResponse, error) {
	return s.resp, nil
}

// When the master key is unusable the server answers OK and puts the reason in
// Status.Message; ListSecretsWithLockReason must surface it. Plain ListSecrets
// drops the reason — which is why `rune get secrets` listed names with no hint
// the data was locked — but must still not error.
func TestListSecretsWithLockReason_SurfacesOKStatusMessage(t *testing.T) {
	const reason = "the secret master key is missing; set it and restart runed"
	sc := &SecretClient{
		client: &Client{options: &ClientOptions{CallTimeout: time.Second}},
		logger: log.NewTestLogger(),
		svc: lockReasonSecretSvc{resp: &generated.ListSecretsResponse{
			Status: &generated.Status{Code: int32(codes.OK), Message: reason},
		}},
	}

	if _, got, err := sc.ListSecretsWithLockReason("default", "", ""); err != nil || got != reason {
		t.Fatalf("ListSecretsWithLockReason = (reason=%q err=%v), want (%q, nil)", got, err, reason)
	}
	if _, err := sc.ListSecrets("default", "", ""); err != nil {
		t.Fatalf("ListSecrets must still succeed: %v", err)
	}
}
