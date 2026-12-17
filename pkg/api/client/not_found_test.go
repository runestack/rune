package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Only a NotFound answer wraps ErrNotFound; the text is unchanged.
func TestConvertGRPCError_OnlyNotFoundWrapsErrNotFound(t *testing.T) {
	missing := convertGRPCError("delete configmap", status.Error(codes.NotFound, "configmap not found: default/c"))
	assert.ErrorIs(t, missing, ErrNotFound)
	assert.Equal(t, "resource not found: configmap not found: default/c", missing.Error())

	failed := convertGRPCError("delete configmap", status.Error(codes.Internal, "delete: file with ID: 3 not found"))
	assert.False(t, errors.Is(failed, ErrNotFound), "%v", failed)
}

func TestConvertGRPCError_PermissionDenied(t *testing.T) {
	err := convertGRPCError("reveal", status.Error(codes.PermissionDenied, "needs releases:reveal"))
	assert.ErrorIs(t, err, ErrPermissionDenied)
	assert.Equal(t, "permission denied: needs releases:reveal", err.Error())
}

// errServiceSvc answers every service RPC with err.
type errServiceSvc struct {
	generated.ServiceServiceClient
	err error
}

func (s errServiceSvc) GetService(context.Context, *generated.GetServiceRequest, ...grpc.CallOption) (*generated.ServiceResponse, error) {
	return nil, s.err
}

func (s errServiceSvc) UpdateService(context.Context, *generated.UpdateServiceRequest, ...grpc.CallOption) (*generated.ServiceResponse, error) {
	return nil, s.err
}

func (s errServiceSvc) DeleteService(context.Context, *generated.DeleteServiceRequest, ...grpc.CallOption) (*generated.DeleteServiceResponse, error) {
	return nil, s.err
}

func (s errServiceSvc) RestartService(context.Context, *generated.RestartServiceRequest, ...grpc.CallOption) (*generated.RestartServiceResponse, error) {
	return nil, s.err
}

func (s errServiceSvc) ScaleService(context.Context, *generated.ScaleServiceRequest, ...grpc.CallOption) (*generated.ServiceResponse, error) {
	return nil, s.err
}

// The CLI decides a service is missing with errors.Is(err, ErrNotFound): the
// shorthand `rune delete X` falls through to other kinds on it, and
// --ignore-not-found passes it. So every service call wraps it on NotFound,
// and never for another code whose text says "not found".
func TestServiceClient_OnlyNotFoundWrapsErrNotFound(t *testing.T) {
	calls := map[string]func(*ServiceClient) error{
		"get": func(c *ServiceClient) error { _, err := c.GetService("default", "web"); return err },
		"update": func(c *ServiceClient) error {
			return c.UpdateService(&types.Service{Name: "web", Namespace: "default"}, false)
		},
		"delete": func(c *ServiceClient) error {
			_, err := c.DeleteServiceWithRequest(&generated.DeleteServiceRequest{Name: "web", Namespace: "default"})
			return err
		},
		"restart": func(c *ServiceClient) error { _, _, err := c.RestartService("default", "web"); return err },
		"scale": func(c *ServiceClient) error {
			_, err := c.ScaleServiceWithRequest(&generated.ScaleServiceRequest{Name: "web", Namespace: "default", Scale: 1})
			return err
		},
	}
	client := func(err error) *ServiceClient {
		return &ServiceClient{
			client: &Client{options: &ClientOptions{CallTimeout: time.Second}},
			logger: log.NewTestLogger(),
			svc:    errServiceSvc{err: err},
		}
	}
	missing := client(status.Error(codes.NotFound, "service not found: web"))
	failed := client(status.Error(codes.Internal, "failed to get service: file with ID: 3 not found"))
	for name, call := range calls {
		assert.ErrorIs(t, call(missing), ErrNotFound, name)
		assert.False(t, errors.Is(call(failed), ErrNotFound), "%s: an Internal error is not a missing service", name)
	}
}
