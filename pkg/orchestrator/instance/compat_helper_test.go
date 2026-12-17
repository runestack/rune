package instance

import (
	"context"

	"github.com/runestack/rune/pkg/types"
)

// IsInstanceCompatibleWithService is the boolean view of ClassifyInstance,
// for tests that only ask whether an instance needs action.
func (c *Controller) IsInstanceCompatibleWithService(ctx context.Context, instance *types.Instance, service *types.Service) (bool, string) {
	v := c.ClassifyInstance(ctx, instance, service)
	return v.Compatible(), v.Reason
}
