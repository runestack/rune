package releasectl

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
)

// serviceNotes collects, per payload key, what a cast changes on a service
// without it reaching what is already running: the instances, or the volumes
// its claim templates made. It reads current state before anything is
// applied; a lookup that fails only loses the note.
func (c *Controller) serviceNotes(ctx context.Context, p Payloads) map[string][]string {
	notes := map[string][]string{}
	for key, rendered := range p.Services {
		if rendered == nil {
			continue
		}
		var n []string
		stored, err := c.orch.GetService(ctx, rendered.Namespace, rendered.Name)
		if err != nil {
			stored = nil
		}
		if stored != nil {
			n = append(n, nextRollNotes(stored, rendered)...)
		}
		if hasClaimTemplate(rendered) {
			vols, err := c.volumes.List(ctx, rendered.Namespace)
			if err != nil {
				c.log.Debug("Cannot list volumes for cast notes",
					log.Str("namespace", rendered.Namespace), log.Err(err))
			}
			n = append(n, claimTemplateNotes(stored, rendered, vols)...)
		}
		if len(n) > 0 {
			notes[key] = n
		}
	}
	return notes
}

// addSkippedInitSteps notes the init steps that didn't run since started because
// their volume holds data: the service may be running on a volume that was never
// initialized.
func (c *Controller) addSkippedInitSteps(ctx context.Context, notes map[string][]string, p Payloads, started time.Time) {
	for key, svc := range p.Services {
		if svc == nil || len(svc.InitSteps) == 0 {
			continue
		}
		instances, err := c.orch.ListInstances(ctx, svc.Namespace)
		if err != nil {
			c.log.Warn("Cannot tell whether init steps were skipped", log.Str("service", svc.Name), log.Err(err))
			continue
		}
		for _, in := range instances {
			if in.ServiceName != svc.Name {
				continue
			}
			for _, st := range in.InitStates {
				if st.Reason == types.InitStepReasonVolumeInUse && !st.FinishedAt.Before(started) {
					notes[key] = append(notes[key], fmt.Sprintf("init step %q didn't run on %s: %s", st.Name, in.Name, st.Message))
				}
			}
		}
	}
}

// annotatePlan attaches the notes to the plan's changes for those services.
func annotatePlan(plan *release.Plan, notes map[string][]string) {
	if plan == nil {
		return
	}
	for i := range plan.Changes {
		if n, ok := notes[plan.Changes[i].Ref.Key()]; ok {
			plan.Changes[i].Notes = append(slices.Clone(n), plan.Changes[i].Notes...)
		}
	}
}

// nextRollNotes names the edited fields that are copied onto an instance
// when it is created, so running instances keep the old value until they
// are replaced. A template change replaces them anyway, so it needs no note.
func nextRollNotes(stored, rendered *types.Service) []string {
	if stored.Scale == 0 || rendered.Scale == 0 ||
		stored.CalculateTemplateHash() != rendered.CalculateTemplateHash() {
		return nil
	}
	var fields []string
	if !maps.Equal(stored.Labels, rendered.Labels) {
		fields = append(fields, "labels")
	}
	// The process runner pulls no image.
	if rendered.Runtime != types.RuntimeTypeProcess &&
		(effectiveImagePull(stored) != effectiveImagePull(rendered) ||
			stored.ImagePullAnonymous != rendered.ImagePullAnonymous) {
		fields = append(fields, "imagePull")
	}
	if len(fields) == 0 {
		return nil
	}
	return []string{fmt.Sprintf(
		"%s: running instances pick this up when they are next replaced (e.g. rune restart)",
		strings.Join(fields, ", "))}
}

// claimTemplateNotes compares each claim template this cast changes with the
// volumes it has already made. A replica reattaches its existing volume by
// name, so those volumes keep what they were created with, whatever the
// template now says. stored is the service before this cast, or nil: a
// template it already had was noted when it changed, and repeating that on
// every later cast would bury the note. What happens to the policy of kept
// volumes once this cast is deployed is said for an old template too.
func claimTemplateNotes(stored, svc *types.Service, vols []*types.Volume) []string {
	var notes []string
	for _, m := range svc.Volumes {
		if m.ClaimTemplate == nil {
			continue
		}
		unchanged := sameClaimTemplate(stored, m)
		existing := claimTemplateVolumes(svc, m.Name, vols)
		if len(existing) == 0 {
			continue
		}
		var sizes []string
		otherDiff, keptTakeRetain, keptStayRetain := false, false, false
		for _, v := range existing {
			if v.Size != m.ClaimTemplate.Size && !slices.Contains(sizes, v.Size) {
				sizes = append(sizes, v.Size)
			}
			// An empty class means the default, which the volume records
			// under its resolved name.
			classDiffers := m.ClaimTemplate.StorageClassName != "" && v.StorageClassName != m.ClaimTemplate.StorageClassName
			policyDiffers := cmp.Or(v.OwnReclaimPolicy(), types.ReclaimPolicyRetain) != cmp.Or(m.ClaimTemplate.ReclaimPolicy, types.ReclaimPolicyRetain)
			if policyDiffers && v.Kept != nil {
				stays := v.OwnReclaimPolicy() != types.ReclaimPolicyDelete
				policyDiffers, keptTakeRetain, keptStayRetain = false, keptTakeRetain || !stays, keptStayRetain || stays
			}
			if classDiffers || policyDiffers || v.AccessMode != m.ClaimTemplate.AccessMode ||
				!maps.Equal(v.Parameters, m.ClaimTemplate.Parameters) {
				otherDiff = true
			}
		}
		sort.Strings(sizes)
		switch {
		case unchanged:
		case len(sizes) > 0:
			notes = append(notes, fmt.Sprintf(
				"volume %s: existing volumes stay %s; only replicas without a volume yet get %s",
				m.Name, strings.Join(sizes, ", "), m.ClaimTemplate.Size))
		case otherDiff:
			notes = append(notes, fmt.Sprintf(
				"volume %s: the claim template change applies only to replicas without a volume yet", m.Name))
		}
		if keptTakeRetain {
			notes = append(notes, fmt.Sprintf("volume %s: volumes that were kept get its reclaimPolicy, retain, unless a release declares them", m.Name))
		}
		if keptStayRetain {
			notes = append(notes, fmt.Sprintf("volume %s: volumes that were kept with reclaimPolicy retain stay that way, though the claimTemplate says %s", m.Name, m.ClaimTemplate.ReclaimPolicy))
		}
	}
	return notes
}

// claimTemplateVolumes finds the per-replica volumes a claim template made
// for svc: named <mount>-<service>-<ordinal> and owned by the service.
func claimTemplateVolumes(svc *types.Service, mount string, vols []*types.Volume) []*types.Volume {
	prefix := mount + "-" + svc.Name + "-"
	owner := svc.Namespace + "/" + svc.Name
	var out []*types.Volume
	for _, v := range vols {
		if v == nil || v.OwnerService != owner || !strings.HasPrefix(v.Name, prefix) {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(v.Name, prefix)); err == nil {
			out = append(out, v)
		}
	}
	return out
}

func sameClaimTemplate(stored *types.Service, m types.VolumeMount) bool {
	if stored == nil {
		return false
	}
	for _, sm := range stored.Volumes {
		if sm.Name == m.Name && sm.ClaimTemplate != nil {
			return reflect.DeepEqual(*sm.ClaimTemplate, *m.ClaimTemplate)
		}
	}
	return false
}

func hasClaimTemplate(s *types.Service) bool {
	for _, m := range s.Volumes {
		if m.ClaimTemplate != nil {
			return true
		}
	}
	return false
}

func effectiveImagePull(s *types.Service) string {
	if s.ImagePull == "" {
		return types.ImagePullAlways
	}
	return s.ImagePull
}
