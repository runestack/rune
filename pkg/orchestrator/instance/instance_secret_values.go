package instance

import (
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/runestack/rune/pkg/runner"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
)

// secretHidingRunner removes secrets from the errors of what starts an
// instance. Those end up in its status, events and the log. The runner is the
// only one here that is given the values, so nothing else can repeat them.
type secretHidingRunner struct {
	runner.Runner
	secrets []string
	service *types.Service
}

func (r secretHidingRunner) Create(ctx context.Context, instance *types.Instance) error {
	return hideSecrets(r.Runner.Create(ctx, instance), r.secrets, r.service)
}

func (r secretHidingRunner) Start(ctx context.Context, instance *types.Instance) error {
	return hideSecrets(r.Runner.Start(ctx, instance), r.secrets, r.service)
}

func (r secretHidingRunner) RunInit(ctx context.Context, instance *types.Instance, step types.InitStep) (int, error) {
	code, err := r.Runner.RunInit(ctx, instance, step)
	return code, hideSecrets(err, r.secrets, r.service)
}

func hideSecrets(err error, secrets []string, service *types.Service) error {
	if err == nil {
		return nil
	}
	spec := *service
	spec.StatusReason, spec.StatusMessage, spec.Instances = "", "", nil // may repeat an earlier error
	spec.ID, spec.Metadata = "", nil                                    // a short number is easily in an ID or a time by chance
	visible, _ := json.Marshal(&spec)
	return utils.HideValues(err, secrets, string(visible))
}

// HideInstanceSecrets removes from err what the stored instance was given and
// service doesn't show.
func HideInstanceSecrets(err error, instance *types.Instance, service *types.Service) error {
	env := maps.Clone(instance.Environment)
	delete(env, "RUNE_INSTANCE_ID")
	values := slices.Collect(maps.Values(env))
	if instance.Metadata != nil {
		for _, mount := range instance.Metadata.SecretMounts {
			values = slices.AppendSeq(values, maps.Values(mount.Data))
		}
	}
	return hideSecrets(err, values, service)
}
