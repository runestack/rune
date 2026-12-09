package client

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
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
