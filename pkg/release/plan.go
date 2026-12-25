// Package release implements the stateful runeset release model: the 3-way
// reconcile plan that turns a rendered cast into create/update/prune/adopt
// actions against the cluster.
//
// Design: _docs/plugins/RUNESET_STATEFUL_RELEASES.md and CAST_REFACTOR_PLAN.md.
// This package is the pure planning core — it computes WHAT a cast will do; the
// server-side ReleaseController executes the plan (apply, verify, prune-last).
package release

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/runestack/rune/pkg/types"
)

// Action is the reconcile verb planned for a single resource.
type Action string

const (
	// ActionCreate — resource is desired and does not exist; create and own it.
	ActionCreate Action = "create"
	// ActionUpdate — resource is desired and already owned by this release.
	ActionUpdate Action = "update"
	// ActionPrune — resource was owned by the previous revision but is no longer
	// desired; delete it (runs last, after verify — Decision D3).
	ActionPrune Action = "prune"
	// ActionAdopt — resource exists but is unmanaged or owned elsewhere, and
	// --adopt was given; take ownership.
	ActionAdopt Action = "adopt"
	// ActionReference — inherently-shared cluster-scoped kind (StorageClass,
	// Namespace): ensure it exists but never own or prune it (Decision D2).
	ActionReference Action = "reference"
)

// DesiredResource is one resource the rendered release wants to exist.
type DesiredResource struct {
	Ref types.OwnerRef
	// ContentHash optionally lets the planner skip no-op updates. Empty means
	// "always treat as a potential update" (a finer no-op check is a TODO).
	ContentHash string
}

// Conflict marks a planned change that cannot be applied as-is: the live
// resource is owned by a different release (or unmanaged) and adoption was not
// requested. A plan containing any Conflict is not applyable.
type Conflict struct {
	OwnedBy *types.OwnedBy
	Reason  string
}

// PlannedChange pairs a resource ref with its planned action.
type PlannedChange struct {
	Ref      types.OwnerRef
	Action   Action
	Conflict *Conflict
	// Owner is the release an adopted resource belongs to now, if any.
	Owner string
	// EndsKeep lists volumes that someone chose to keep, and that this change
	// takes into use: once the cast is deployed, their reclaim policy applies.
	EndsKeep []types.OwnerRef
	// Notes are human-readable caveats about the change, e.g. parts of a
	// service update that running instances only pick up when replaced.
	Notes []string
	// Replaces is the version of a service that the change replaces, empty if
	// there is none. It is nil for other resources, and in a plan being executed.
	Replaces *ServiceVersion
}

// ServiceVersion tells two versions of a service apart.
type ServiceVersion struct {
	TemplateGeneration int64
	UpdatedAt          time.Time
}

// Plan is the full set of changes a cast revision will make, in apply order
// (desired resources in input order, then prunes).
type Plan struct {
	Release   string
	Namespace string
	// Revision is the release's revision this was planned against, 0 if it has none.
	Revision int
	// CreatedAt is when that release was created. A purged one that is cast
	// again starts over at revision 1.
	CreatedAt time.Time
	Changes   []PlannedChange
	// Returned are volumes that the release no longer declares, but that stay.
	Returned []ReturnedVolume
}

// ReturnedVolume is a volume that goes with the service whose claimTemplate
// makes it.
type ReturnedVolume struct {
	Volume, Service types.OwnerRef
	// Retain means that the service's claimTemplate says so, and the volume takes
	// that. Otherwise it keeps its own reclaim policy.
	Retain bool
}

// Touched lists all that the plan writes: the changes, and the returned volumes
// as updates. The caller needs rights for each.
func (p *Plan) Touched() []PlannedChange {
	out := slices.Clone(p.Changes)
	for _, r := range p.Returned {
		out = append(out, PlannedChange{Ref: r.Volume, Action: ActionUpdate})
	}
	return out
}

// endsKeep names the volumes of all EndsKeep.
func (p *Plan) endsKeep() []string {
	var out []string
	for _, ch := range p.Changes {
		for _, ref := range ch.EndsKeep {
			out = append(out, ref.Namespace+"/"+ref.Name)
		}
	}
	return out
}

// Same reports whether both plans do the same things to the same revision. Times
// are compared in seconds, which is what the API carries.
func (p *Plan) Same(other *Plan) bool {
	return p.sameChanges(other) && slices.Equal(p.endsKeep(), other.endsKeep())
}

// sameChanges is Same without EndsKeep, which older clients don't know.
func (p *Plan) sameChanges(other *Plan) bool {
	return p.Revision == other.Revision && p.CreatedAt.Unix() == other.CreatedAt.Unix() &&
		slices.EqualFunc(p.Changes, other.Changes, func(a, b PlannedChange) bool {
			return a.Ref == b.Ref && a.Action == b.Action && a.Owner == b.Owner
		})
}

// Applyable reports whether the plan is free of unresolved conflicts.
func (p *Plan) Applyable() bool {
	for i := range p.Changes {
		if p.Changes[i].Conflict != nil {
			return false
		}
	}
	return true
}

// Counts tallies changes by action (for the cast plan display block).
func (p *Plan) Counts() map[Action]int {
	out := make(map[Action]int)
	for i := range p.Changes {
		out[p.Changes[i].Action]++
	}
	return out
}

// HasPrune reports whether the plan deletes anything. Used to refuse --detach on
// destructive plans (Decision C3: create/update-only detach).
func (p *Plan) HasPrune() bool {
	for i := range p.Changes {
		if p.Changes[i].Action == ActionPrune {
			return true
		}
	}
	return false
}

// Moves lists what the plan replaces with a resource of the same name in another
// namespace. With fileNamespaces, one that the release already has there isn't a
// move: the file names both, or did. Otherwise the client may have put it there.
func (p *Plan) Moves(fileNamespaces bool) []string {
	var moves []string
	for i, from := range p.movedFrom(fileNamespaces) {
		ref := p.Changes[i].Ref
		for _, old := range from {
			moves = append(moves, fmt.Sprintf("%s %s: %s → %s", ref.ResourceType, ref.Name, old, ref.Namespace))
		}
	}
	return moves
}

// movedFrom has the namespaces that each of the plan's changes moves from.
func (p *Plan) movedFrom(fileNamespaces bool) [][]string {
	pruned := map[string][]string{}
	for _, ch := range p.Changes {
		if ch.Action == ActionPrune {
			name := string(ch.Ref.ResourceType) + " " + ch.Ref.Name
			pruned[name] = append(pruned[name], ch.Ref.Namespace)
		}
	}
	from := make([][]string, len(p.Changes))
	for i, ch := range p.Changes {
		if ch.Action == ActionCreate || ch.Action == ActionAdopt || ch.Action == ActionUpdate && !fileNamespaces {
			from[i] = pruned[string(ch.Ref.ResourceType)+" "+ch.Ref.Name]
		}
	}
	return from
}

// LiveState is the observed live state of a single resource.
type LiveState struct {
	Exists bool
	// OwnedBy is the OwnedBy stamp found on the live resource, or nil if the
	// resource is unmanaged (exists but carries no release ownership).
	OwnedBy *types.OwnedBy
	// MadeBy is the service that made a volume from its claimTemplate, if any.
	MadeBy types.OwnerRef
	// Kept means that a volume is kept on purpose, so that no prune deletes it.
	Kept bool
}

// LiveLookup reports the live state of a resource. Implemented server-side
// against the store/orchestrator; faked in tests.
type LiveLookup interface {
	Lookup(ref types.OwnerRef) (LiveState, error)
}

// Options tune planning.
type Options struct {
	// Adopt allows taking over resources that exist but are unmanaged or owned
	// by a different release (the --adopt flag).
	Adopt bool
	// Uses says what the services of the cast mount, by their key.
	Uses map[string]Uses
}

// Uses is what a service mounts: volumes by name, and those that its replicas
// have from a claimTemplate. Templates has the reclaim policies by mount.
type Uses struct {
	Volumes   []types.OwnerRef
	Templates map[string]types.ReclaimPolicy
}

// UsesOf lists what each of services mounts, by the service's key.
func UsesOf(services map[string]*types.Service) map[string]Uses {
	out := map[string]Uses{}
	for key, svc := range services {
		if svc == nil {
			continue
		}
		u := Uses{Templates: map[string]types.ReclaimPolicy{}}
		for _, m := range svc.Volumes {
			switch {
			case m.ClaimTemplate != nil:
				u.Templates[m.Name] = cmp.Or(m.ClaimTemplate.ReclaimPolicy, types.ReclaimPolicyRetain)
			case m.Claim != nil:
				namespace, name := m.Claim.Volume(svc.Namespace)
				u.Volumes = append(u.Volumes, types.OwnerRef{ResourceType: types.ResourceTypeVolume, Namespace: types.NS(namespace), Name: name})
			}
		}
		out[key] = u
	}
	return out
}

// template returns the reclaim policy of the claimTemplate that service has
// volume from, at any scale: a paused service comes back for its data.
func (o Options) template(service, volume types.OwnerRef) (types.ReclaimPolicy, bool) {
	if types.NS(service.Namespace) != types.NS(volume.Namespace) {
		return "", false
	}
	for mount, policy := range o.Uses[service.Key()].Templates {
		if _, ok := types.ClaimTemplateOrdinal(volume.Name, mount, service.Name); ok {
			return policy, true
		}
	}
	return "", false
}

// isSharedClusterKind returns true for inherently-shared, cluster-scoped kinds
// that are referenced rather than owned (Decision D2).
func isSharedClusterKind(rt types.ResourceType) bool {
	switch rt {
	case types.ResourceTypeStorageClass, types.ResourceTypeNamespace:
		return true
	default:
		return false
	}
}

// BuildPlan computes the 3-way reconcile between the desired set, the current
// release record (nil for a first install), and live state.
//
// Ownership is read from the live resource's stamp, never from the record
// alone: what the record lists may have been deleted and recreated by
// someone else since.
//
// Rules:
//   - Shared cluster-scoped kinds (StorageClass, Namespace) are ActionReference:
//     ensured-present, never owned or pruned.
//   - A desired resource that doesn't exist live → ActionCreate.
//   - A desired resource whose live stamp is this release's → ActionUpdate.
//   - A desired resource that exists live but isn't ours → ActionAdopt if opts.Adopt,
//     else a Conflict.
//   - A resource in current.Owns or current.PendingPrune that isn't desired →
//     ActionPrune, unless it now belongs to someone else, which is dropped from
//     the release untouched.
//   - A volume that would be pruned but that a service of the cast made → goes back
//     to that service. One that a service only mounts → Conflict.
func BuildPlan(releaseName, namespace string, desired []DesiredResource, current *types.Release, live LiveLookup, opts Options) (*Plan, error) {
	plan := &Plan{Release: releaseName, Namespace: namespace}

	// Index what the previous revisions left behind.
	ours := current.Cleanup()
	owned := map[string]bool{}
	if current != nil {
		plan.Revision, plan.CreatedAt = current.Revision, current.CreatedAt
	}
	for _, ref := range ours {
		owned[ref.Key()] = true
	}

	desiredKeys := map[string]bool{}

	for _, d := range desired {
		desiredKeys[d.Ref.Key()] = true

		// Shared cluster-scoped kinds are referenced, never owned.
		if isSharedClusterKind(d.Ref.ResourceType) {
			plan.Changes = append(plan.Changes, PlannedChange{Ref: d.Ref, Action: ActionReference})
			continue
		}

		state, err := live.Lookup(d.Ref)
		if err != nil {
			return nil, err
		}

		switch {
		case !state.Exists:
			plan.Changes = append(plan.Changes, PlannedChange{Ref: d.Ref, Action: ActionCreate})
		case state.OwnedBy.IsRelease(releaseName, namespace):
			// Ours, whether or not the record lists it.
			plan.Changes = append(plan.Changes, PlannedChange{Ref: d.Ref, Action: ActionUpdate})
		case opts.Adopt:
			plan.Changes = append(plan.Changes, PlannedChange{Ref: d.Ref, Action: ActionAdopt, Owner: OwnerName(state.OwnedBy)})
		default:
			reason := "resource exists and is unmanaged; pass --adopt to take ownership"
			if state.OwnedBy != nil {
				reason = "resource is owned by release \"" + OwnerName(state.OwnedBy) + "\"; pass --adopt to take ownership"
			}
			if owned[d.Ref.Key()] {
				reason = "this release created it, but it has been replaced since: " + reason
			}
			plan.Changes = append(plan.Changes, PlannedChange{
				Ref:      d.Ref,
				Action:   ActionAdopt,
				Conflict: &Conflict{OwnedBy: state.OwnedBy, Reason: reason},
			})
		}
	}

	// Prune: previously owned, no longer desired. Shared kinds are never owned,
	// so they never reach here.
	for _, ref := range ours {
		if desiredKeys[ref.Key()] {
			continue
		}
		state, err := live.Lookup(ref)
		if err != nil {
			return nil, err
		}
		if state.Exists && !state.OwnedBy.IsRelease(releaseName, namespace) {
			continue
		}
		if maker := makerOf(ref, state, desired, opts); desiredKeys[maker.Key()] {
			policy, _ := opts.template(maker, ref)
			plan.Returned = append(plan.Returned, ReturnedVolume{Volume: ref, Service: maker, Retain: policy == types.ReclaimPolicyRetain})
			continue
		}
		prune := PlannedChange{Ref: ref, Action: ActionPrune, Conflict: inUse(ref, state, desired, opts)}
		if slices.Contains(current.PendingPrune, ref) {
			prune.Notes = []string{"left over from an earlier cast that didn't finish"}
		}
		plan.Changes = append(plan.Changes, prune)
	}

	return plan, nil
}

// makerOf is the service that made the volume from its claimTemplate. If none
// did, as the release declared it first, it is the one that would make it now.
func makerOf(ref types.OwnerRef, state LiveState, desired []DesiredResource, opts Options) types.OwnerRef {
	if !state.Exists || ref.ResourceType != types.ResourceTypeVolume || state.MadeBy != (types.OwnerRef{}) {
		return state.MadeBy
	}
	for _, d := range desired {
		if _, ok := opts.template(d.Ref, ref); ok {
			return d.Ref
		}
	}
	return types.OwnerRef{}
}

// inUse is the conflict of deleting a volume that a service of the same cast
// needs, or nil.
func inUse(ref types.OwnerRef, state LiveState, desired []DesiredResource, opts Options) *Conflict {
	if !state.Exists || ref.ResourceType != types.ResourceTypeVolume {
		return nil
	}
	for _, d := range desired {
		// A kept volume isn't deleted, but a claimTemplate ends that it is kept.
		_, ok := opts.template(d.Ref, ref)
		if !ok && (state.Kept || !slices.Contains(opts.Uses[d.Ref.Key()].Volumes, ref)) {
			continue
		}
		return VolumeNeeded(state.OwnedBy, "service "+d.Ref.Namespace+"/"+d.Ref.Name)
	}
	return nil
}

// VolumeNeeded is the conflict of deleting a volume that who still needs.
func VolumeNeeded(owner *types.OwnedBy, who string) *Conflict {
	return &Conflict{OwnedBy: owner, Reason: "the release no longer declares this volume, so its data could be deleted, but " +
		who + " still needs it; declare it again, or first move it to a release of its own: " +
		"cast a file with only the volume, with --adopt and another --release"}
}

// OwnerName identifies the release that owns a resource, empty for none.
func OwnerName(o *types.OwnedBy) string {
	if o == nil {
		return ""
	}
	if o.Namespace == "" {
		return o.Release
	}
	return o.Namespace + "/" + o.Release
}
