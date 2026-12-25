package reconciler

// RUNE-042 Phase 3: the planner's table and property tests. This is where the
// design's real risk gets retired — before any reconciler wiring exists.

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	instancectl "github.com/runestack/rune/pkg/orchestrator/instance"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- fixtures -------------------------------------------------------------

var planBase = time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)

// view builds an instanceView. age orders instances for retirement (larger =
// older), so callers can express "retire the oldest" expectations directly.
func view(name string, class instancectl.CompatClass, available bool, ageSeconds int) instanceView {
	inst := &types.Instance{
		ID:        name,
		Name:      name,
		CreatedAt: planBase.Add(-time.Duration(ageSeconds) * time.Second),
		Status:    types.InstanceStatusRunning,
	}
	if !available {
		inst.Status = types.InstanceStatusStarting
	}
	return instanceView{
		Instance:  inst,
		Class:     class,
		Running:   available,
		Ready:     available,
		Available: available,
	}
}

// surgeable is the derived params for a service that can run two copies.
func surgeable() types.UpdateParams {
	return types.UpdateParams{Type: types.UpdateRolling, Extra: 1, Dip: 0}
}

// exclusive is the derived params for one that cannot (claimTemplate volume,
// hostPort, or process runtime).
func exclusive() types.UpdateParams {
	return types.UpdateParams{Type: types.UpdateRolling, Extra: 0, Dip: 1}
}

func retireNames(p updatePlan) []string {
	out := make([]string, 0, len(p.Retire))
	for _, i := range p.Retire {
		out = append(out, i.Name)
	}
	return out
}

// --- the design's worked example (§7.2) -----------------------------------

// A surge-capable scale-4 service updating from a template change must never
// drop below 4 serving instances, and must converge.
func TestPlanUpdate_WorkedExample(t *testing.T) {
	// Tick 1: four outdated and available. One spare allowed, no dip.
	insts := []instanceView{
		view("A", instancectl.CompatOutdated, true, 40),
		view("B", instancectl.CompatOutdated, true, 30),
		view("C", instancectl.CompatOutdated, true, 20),
		view("D", instancectl.CompatOutdated, true, 10),
	}
	p := planUpdate(updateInput{Scale: 4, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Equal(t, 1, p.Create, "tick 1: create the spare")
	assert.Empty(t, p.Retire, "tick 1: nothing may retire while availability is exactly at scale")
	assert.False(t, p.Holding)

	// Tick 2: the replacement exists but is not yet ready.
	insts = append(insts, view("E", instancectl.CompatOK, false, 0))
	p = planUpdate(updateInput{Scale: 4, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Equal(t, 0, p.Create, "tick 2: the surge slot is taken")
	assert.Empty(t, p.Retire, "tick 2: E is not serving yet, so nothing may go")
	assert.True(t, p.Holding, "tick 2: this is the waiting state")

	// Tick 3: E becomes available -> the oldest outdated instance may retire.
	insts[4] = view("E", instancectl.CompatOK, true, 0)
	p = planUpdate(updateInput{Scale: 4, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Equal(t, []string{"A"}, retireNames(p), "tick 3: retire the oldest outdated instance")
	assert.Equal(t, 0, p.Create)

	// Tick 4: A is gone -> the surge slot frees up again.
	insts = []instanceView{
		view("B", instancectl.CompatOutdated, true, 30),
		view("C", instancectl.CompatOutdated, true, 20),
		view("D", instancectl.CompatOutdated, true, 10),
		view("E", instancectl.CompatOK, true, 0),
	}
	p = planUpdate(updateInput{Scale: 4, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Equal(t, 1, p.Create, "tick 4: create the next replacement")
	assert.Empty(t, p.Retire)
}

// A converged service must be completely quiet — no spare left behind.
func TestPlanUpdate_ConvergedIsQuiet(t *testing.T) {
	insts := []instanceView{
		view("a", instancectl.CompatOK, true, 30),
		view("b", instancectl.CompatOK, true, 20),
	}
	p := planUpdate(updateInput{Scale: 2, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Equal(t, 0, p.Create, "the surge allowance must not create a permanent spare")
	assert.Empty(t, p.Retire)
	assert.Empty(t, p.Repair)
	assert.False(t, p.Holding, "no update in flight means not holding")
}

// --- the wedge the design calls out (§7.1 rule 3) -------------------------

// The double-push: an operator casts a fix while the previous replacement is
// still stuck Starting. With dip=0 the retire budget is 0, so gating the
// not-available instance on the budget would hold until the stall deadline
// with the fix one delete away.
func TestPlanUpdate_NotAvailableOutdatedRetiresOutsideBudget(t *testing.T) {
	insts := []instanceView{
		view("old", instancectl.CompatOutdated, true, 60),
		view("stuck", instancectl.CompatOutdated, false, 30), // never became ready
	}
	p := planUpdate(updateInput{Scale: 2, Params: exclusive(), Instances: insts, Now: planBase})

	assert.Contains(t, retireNames(p), "stuck",
		"an outdated instance that serves nobody must be retirable regardless of the budget")
	assert.NotContains(t, retireNames(p), "old",
		"the serving instance must still be protected by the budget")
}

// The same rule must not let the floor be breached: retiring non-available
// instances is free precisely because they were never counted as serving.
func TestPlanUpdate_FloorHoldsWhileRetiringUnavailable(t *testing.T) {
	insts := []instanceView{
		view("s1", instancectl.CompatOutdated, false, 40),
		view("s2", instancectl.CompatOutdated, false, 30),
		view("ok", instancectl.CompatOutdated, true, 20),
	}
	p := planUpdate(updateInput{Scale: 3, Params: surgeable(), Instances: insts, Now: planBase})
	assert.ElementsMatch(t, []string{"s1", "s2"}, retireNames(p))
	assert.NotContains(t, retireNames(p), "ok", "the only serving instance must survive with dip=0")
}

// --- repair is unbudgeted -------------------------------------------------

func TestPlanUpdate_RepairIsUnbudgeted(t *testing.T) {
	insts := []instanceView{
		view("broken", instancectl.CompatBroken, false, 40),
		view("a", instancectl.CompatOK, true, 30),
		view("b", instancectl.CompatOK, true, 20),
	}
	p := planUpdate(updateInput{Scale: 3, Params: surgeable(), Instances: insts, Now: planBase})

	require.Len(t, p.Repair, 1)
	assert.Equal(t, "broken", p.Repair[0].Name, "crash recovery must never wait on the update budget")
	assert.Empty(t, p.Retire)
}

// A broken instance must not starve behind an exhausted update budget.
func TestPlanUpdate_RepairProceedsDuringUpdate(t *testing.T) {
	insts := []instanceView{
		view("old1", instancectl.CompatOutdated, true, 50),
		view("old2", instancectl.CompatOutdated, true, 40),
		view("broken", instancectl.CompatBroken, false, 30),
		view("new", instancectl.CompatOK, false, 10), // surge slot taken, not ready
	}
	p := planUpdate(updateInput{Scale: 3, Params: surgeable(), Instances: insts, Now: planBase})

	require.Len(t, p.Repair, 1)
	assert.Equal(t, "broken", p.Repair[0].Name)
}

// A plan that both repairs and creates must not over-provision: a repair
// recreates at the current template, so it fills one of the slots the create
// step would otherwise ask for.
func TestPlanUpdate_RepairAndCreateDoNotOverProvision(t *testing.T) {
	insts := []instanceView{
		view("broken", instancectl.CompatBroken, false, 40),
		view("ok", instancectl.CompatOK, true, 30),
	}
	p := planUpdate(updateInput{Scale: 2, Params: surgeable(), Instances: insts, Now: planBase})

	require.Len(t, p.Repair, 1)
	assert.Equal(t, 0, p.Create,
		"the repair already produces the second current-template instance")

	// After the repair lands, the service is at scale and quiet.
	settled := []instanceView{
		view("ok", instancectl.CompatOK, true, 30),
		view("repaired", instancectl.CompatOK, true, 0),
	}
	p = planUpdate(updateInput{Scale: 2, Params: surgeable(), Instances: settled, Now: planBase})
	assert.Equal(t, 0, p.Create)
	assert.Empty(t, p.Retire)
}

// --- recreate -------------------------------------------------------------

func TestPlanUpdate_RecreateTakesEverythingDownFirst(t *testing.T) {
	params := types.UpdateParams{Type: types.UpdateRecreate, Extra: 0, Dip: 3}
	insts := []instanceView{
		view("a", instancectl.CompatOutdated, true, 30),
		view("b", instancectl.CompatOutdated, true, 20),
		view("c", instancectl.CompatOutdated, true, 10),
	}
	p := planUpdate(updateInput{Scale: 3, Params: params, Instances: insts, Now: planBase})

	assert.ElementsMatch(t, []string{"a", "b", "c"}, retireNames(p), "recreate retires all at once")
	assert.Equal(t, 0, p.Create, "and creates nothing until they are gone")

	// Once they are gone, it refills.
	p = planUpdate(updateInput{Scale: 3, Params: params, Instances: nil, Now: planBase})
	assert.Equal(t, 3, p.Create)
}

// --- scale-down folded in (§8.1) -----------------------------------------

// The collision this fold exists to prevent: with a standalone scale-down,
// a surged replacement (or the instance it replaces) gets retired mid-update
// with no regard for readiness.
func TestPlanUpdate_ScaleDownDoesNotFightTheSurge(t *testing.T) {
	insts := []instanceView{
		view("A", instancectl.CompatOutdated, true, 40),
		view("B", instancectl.CompatOutdated, true, 30),
		view("C", instancectl.CompatOutdated, true, 20),
		view("D", instancectl.CompatOutdated, true, 10),
		view("E", instancectl.CompatOK, false, 0), // the surged replacement, still starting
	}
	p := planUpdate(updateInput{Scale: 4, Params: surgeable(), Instances: insts, Now: planBase})

	assert.Empty(t, p.Retire,
		"five instances at scale 4 is the surge allowance, not excess — nothing may be retired")
	assert.True(t, p.Holding)
}

// A genuine scale-down still converges, retiring the oldest — the
// pre-RUNE-042 behaviour (which sorted newest-first and deleted the tail).
func TestPlanUpdate_GenuineScaleDownRetiresOldest(t *testing.T) {
	insts := []instanceView{
		view("oldest", instancectl.CompatOK, true, 40),
		view("middle", instancectl.CompatOK, true, 30),
		view("newest", instancectl.CompatOK, true, 10),
	}
	p := planUpdate(updateInput{Scale: 1, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Equal(t, []string{"oldest", "middle"}, retireNames(p))
}

// Scaling down mid-update should shed the old template preferentially.
func TestPlanUpdate_ScaleDownPrefersOutdatedThenBroken(t *testing.T) {
	insts := []instanceView{
		view("current", instancectl.CompatOK, true, 40),
		view("outdated", instancectl.CompatOutdated, true, 30),
		view("broken", instancectl.CompatBroken, false, 20),
	}
	p := planUpdate(updateInput{Scale: 1, Params: surgeable(), Instances: insts, Now: planBase})

	require.Len(t, p.Retire, 2)
	assert.Equal(t, "broken", p.Retire[0].Name, "shed the instance serving nobody first")
	assert.Equal(t, "outdated", p.Retire[1].Name, "then the old template")
	assert.Empty(t, p.Repair, "an instance retired as excess must not also be repaired")
}

// --- scale-up and deficit -------------------------------------------------

func TestPlanUpdate_ScaleUpCreatesDeficit(t *testing.T) {
	insts := []instanceView{view("a", instancectl.CompatOK, true, 30)}
	p := planUpdate(updateInput{Scale: 4, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Equal(t, 3, p.Create, "a scale-up creates the shortfall")
	assert.Empty(t, p.Retire)
}

func TestPlanUpdate_EmptyServiceCreatesToScale(t *testing.T) {
	p := planUpdate(updateInput{Scale: 3, Params: surgeable(), Instances: nil, Now: planBase})
	assert.Equal(t, 3, p.Create)
	assert.False(t, p.Holding)
}

func TestPlanUpdate_ScaleZeroRetiresEverything(t *testing.T) {
	insts := []instanceView{
		view("a", instancectl.CompatOK, true, 30),
		view("b", instancectl.CompatOK, true, 20),
	}
	p := planUpdate(updateInput{Scale: 0, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Len(t, p.Retire, 2)
	assert.Equal(t, 0, p.Create)
}

// --- exclusive services (extra=0, dip=1) ---------------------------------

func TestPlanUpdate_ExclusiveServiceRetiresBeforeCreating(t *testing.T) {
	insts := []instanceView{
		view("a", instancectl.CompatOutdated, true, 30),
		view("b", instancectl.CompatOutdated, true, 20),
	}
	p := planUpdate(updateInput{Scale: 2, Params: exclusive(), Instances: insts, Now: planBase})
	assert.Equal(t, []string{"a"}, retireNames(p), "one at a time, oldest first")
	assert.Equal(t, 0, p.Create, "no room to create until it is gone")

	// Next tick: the slot is free.
	insts = []instanceView{view("b", instancectl.CompatOutdated, true, 20)}
	p = planUpdate(updateInput{Scale: 2, Params: exclusive(), Instances: insts, Now: planBase})
	assert.Equal(t, 1, p.Create)
}

// --- minReady -------------------------------------------------------------

// newInstanceView is where minReady is applied; a Running instance that has
// not held the state long enough is not yet "serving".
func TestNewInstanceView_MinReadyGate(t *testing.T) {
	justNow := planBase.Add(-1 * time.Second)
	old := planBase.Add(-30 * time.Second)

	fresh := &types.Instance{ID: "fresh", Status: types.InstanceStatusRunning, LastTransitionAt: &justNow}
	settled := &types.Instance{ID: "settled", Status: types.InstanceStatusRunning, LastTransitionAt: &old}

	v := newInstanceView(fresh, instancectl.CompatOK, 5*time.Second, planBase)
	assert.True(t, v.Ready)
	assert.False(t, v.Available, "Running for 1s with a 5s window is not yet serving")

	v = newInstanceView(settled, instancectl.CompatOK, 5*time.Second, planBase)
	assert.True(t, v.Available)

	// Pre-upgrade instances have no timestamp and must not wedge the update.
	legacy := &types.Instance{ID: "legacy", Status: types.InstanceStatusRunning}
	v = newInstanceView(legacy, instancectl.CompatOK, 5*time.Second, planBase)
	assert.True(t, v.Available, "a nil LastTransitionAt must count as available")
}

// An instance withdrawn by its readiness probe is not serving, and when it
// comes back the minimum-ready window runs from the moment it became ready.
func TestNewInstanceView_ReadinessWithdrawal(t *testing.T) {
	old := planBase.Add(-30 * time.Second)
	justNow := planBase.Add(-1 * time.Second)

	unready := &types.Instance{ID: "u", Status: types.InstanceStatusRunning, LastTransitionAt: &old,
		Ready: false, ReadyChangedAt: &justNow}
	v := newInstanceView(unready, instancectl.CompatOK, 5*time.Second, planBase)
	assert.False(t, v.Ready)
	assert.False(t, v.serving())

	back := &types.Instance{ID: "b", Status: types.InstanceStatusRunning, LastTransitionAt: &old,
		Ready: true, ReadyChangedAt: &justNow}
	v = newInstanceView(back, instancectl.CompatOK, 5*time.Second, planBase)
	assert.True(t, v.Ready)
	assert.False(t, v.Available, "ready again 1s ago with a 5s window is not yet serving")
}

// unreadyOutdated is a Running instance at the old template that its readiness
// probe has withdrawn: routed, but not serving.
func unreadyOutdated(name string) instanceView {
	v := view(name, instancectl.CompatOutdated, true, 60)
	v.Ready, v.Available = false, false
	return v
}

// applyPlan advances a simulated service one tick: retirements leave, and
// created instances arrive ready at the current template.
func applyPlan(insts []instanceView, p updatePlan, next *int) []instanceView {
	return applyPlanReady(insts, p, next, true)
}

// applyPlanReady is applyPlan with control over whether replacements ever
// become ready.
func applyPlanReady(insts []instanceView, p updatePlan, next *int, ready bool) []instanceView {
	gone := map[string]bool{}
	for _, r := range p.Retire {
		gone[r.ID] = true
	}
	var out []instanceView
	for _, v := range insts {
		if !gone[v.Instance.ID] {
			out = append(out, v)
		}
	}
	for i := 0; i < p.Create; i++ {
		out = append(out, view(fmt.Sprintf("new%d", *next), instancectl.CompatOK, ready, 60))
		*next++
	}
	return out
}

func converged(insts []instanceView, scale int) bool {
	for _, v := range insts {
		if v.Class == instancectl.CompatOutdated {
			return false
		}
	}
	return len(insts) == scale
}

// A rollout whose outdated instances are all unready — a broken probe, fixed
// by the cast now rolling out — must converge. The availability budget never
// counts them, so before they were retired outside it the plan held forever.
func TestPlanUpdate_UnreadyOutdatedInstancesConverge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params types.UpdateParams
	}{{"cannot surge", exclusive()}, {"can surge", surgeable()}} {
		for scale := 1; scale <= 3; scale++ {
			t.Run(fmt.Sprintf("%s/scale %d", tc.name, scale), func(t *testing.T) {
				var insts []instanceView
				for i := 0; i < scale; i++ {
					insts = append(insts, unreadyOutdated(fmt.Sprintf("old%d", i)))
				}
				next := 0
				for tick := 0; tick < 10*scale && !converged(insts, scale); tick++ {
					p := planUpdate(updateInput{Scale: scale, Params: tc.params, Instances: insts, Now: planBase})
					insts = applyPlan(insts, p, &next)
				}
				if !converged(insts, scale) {
					t.Fatalf("did not converge: %d instance(s) left, %d created", len(insts), next)
				}
			})
		}
	}
}

// In an outage that keeps every replacement from becoming ready, the old
// unready fleet must stay: at most max(dip, 1) replacements wait to serve at
// a time, however many ticks pass. Otherwise a bad new template would leave
// nothing to fall back on.
func TestPlanUpdate_UnreadyRetirementWaitsForReplacements(t *testing.T) {
	twoDip := exclusive()
	twoDip.Dip = 2
	for _, tc := range []struct {
		name    string
		params  types.UpdateParams
		maxGone int
	}{{"dip 1", exclusive(), 1}, {"dip 2", twoDip, 2}, {"can surge", surgeable(), 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var insts []instanceView
			for i := 0; i < 5; i++ {
				insts = append(insts, unreadyOutdated(fmt.Sprintf("old%d", i)))
			}
			next := 0
			for tick := 0; tick < 20; tick++ {
				p := planUpdate(updateInput{Scale: 5, Params: tc.params, Instances: insts, Now: planBase})
				insts = applyPlanReady(insts, p, &next, false)
			}
			old := 0
			for _, v := range insts {
				if v.Class == instancectl.CompatOutdated {
					old++
				}
			}
			assert.GreaterOrEqual(t, old, 5-tc.maxGone, "retired %d of 5 old instances with no replacement ever ready", 5-old)
		})
	}
}

// Unready retirements are bounded per tick, and held entirely while creates
// are blocked: with no replacement possible, retiring warm instances during
// a dependency outage would only leave a cold start for when it recovers.
func TestPlanUpdate_UnreadyRetirementBounded(t *testing.T) {
	insts := []instanceView{unreadyOutdated("a"), unreadyOutdated("b"), unreadyOutdated("c")}

	p := planUpdate(updateInput{Scale: 3, Params: exclusive(), Instances: insts, Now: planBase})
	assert.Len(t, p.Retire, 1, "dip=1 retires one unready instance per tick")

	p = planUpdate(updateInput{Scale: 3, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Len(t, p.Retire, 1, "dip=0 still retires one, or a surge-capable service holds too")

	p = planUpdate(updateInput{Scale: 3, Params: exclusive(), Instances: insts, Now: planBase, CreatesBlocked: true})
	assert.Empty(t, p.Retire, "no unready retirement while no replacement can start")
}

// --- the property that matters -------------------------------------------

// The safety claim of the whole feature, checked mechanically rather than by
// example: no plan may take availability below Scale-dip, and no plan may
// push the instance count above Scale+extra.
//
// This is the property that catches the scale-down collision — a surge-cap
// check alone would not, because retiring a serving instance mid-surge keeps
// the total within cap while breaching the floor.
func TestPlanUpdate_Property_NeverBreachesFloorOrCap(t *testing.T) {
	rng := rand.New(rand.NewSource(20260819))
	classes := []instancectl.CompatClass{instancectl.CompatOK, instancectl.CompatOutdated, instancectl.CompatBroken}

	for trial := 0; trial < 3000; trial++ {
		scale := rng.Intn(6) // 0..5
		params := surgeable()
		if rng.Intn(2) == 0 {
			params = exclusive()
		}
		if rng.Intn(6) == 0 {
			params = types.UpdateParams{Type: types.UpdateRecreate, Extra: 0, Dip: maxInt(scale, 1)}
		}

		n := rng.Intn(8)
		insts := make([]instanceView, 0, n)
		for i := 0; i < n; i++ {
			v := view(
				fmt.Sprintf("i%d", i),
				classes[rng.Intn(len(classes))],
				rng.Intn(2) == 0,
				rng.Intn(100),
			)
			// Terminating instances occupy capacity but serve nobody and must
			// never be selected for retirement twice. Previously ungenerated,
			// which left serving()'s guard, step 1's skip, and liveOutdated's
			// filter with no coverage at all.
			if rng.Intn(8) == 0 {
				v.Terminating = true
				v.Instance.Status = types.InstanceStatusTerminating
			}
			insts = append(insts, v)
		}

		in := updateInput{Scale: scale, Params: params, Instances: insts, Now: planBase}
		before := snapshotCounts(insts)
		p := planUpdate(in)

		// Which serving instances does this plan remove?
		retiredServing := 0
		retiredIDs := map[string]bool{}
		for _, r := range p.Retire {
			retiredIDs[r.ID] = true
		}
		for i := range insts {
			v := &insts[i]
			if retiredIDs[v.Instance.ID] && v.serving() {
				retiredServing++
			}
		}

		// FLOOR: availability after this plan must not fall below Scale-dip
		// — unless it was already below (the planner cannot conjure serving
		// instances, only avoid removing them).
		floor := scale - params.Dip
		if floor < 0 {
			floor = 0
		}
		after := before.available - retiredServing
		if before.available >= floor {
			assert.GreaterOrEqualf(t, after, floor,
				"trial %d: plan drove availability %d -> %d, below the floor %d (scale=%d dip=%d extra=%d type=%s)\n  in:  %s\n  plan: create=%d retire=%v repair=%d",
				trial, before.available, after, floor, scale, params.Dip, params.Extra, params.Type,
				dumpViews(insts), p.Create, retireNames(p), len(p.Repair))
		}

		// CAP: the instance count after this plan must not exceed Scale+extra.
		// The allowance only applies while an update is in flight.
		allowance := 0
		if before.outdated > 0 {
			allowance = params.Extra
		}
		// Same frame as the planner: instances already tearing down are gone.
		nonTerminating := 0
		for i := range insts {
			if !insts[i].Terminating {
				nonTerminating++
			}
		}
		total := nonTerminating - len(p.Retire) + p.Create
		assert.LessOrEqualf(t, total, scale+allowance,
			"trial %d: plan drove the instance count to %d, above the cap %d (scale=%d extra=%d)",
			trial, total, scale+allowance, scale, params.Extra)

		// ROUTED FLOOR: the floor above is expressed in terms of serving(),
		// which is the planner's own definition — a self-referential
		// invariant that cannot catch a bug in that definition. Check the
		// same claim against what the DATAPLANE actually routes (Status ==
		// Running, no minimum-ready window), which is the thing users
		// experience as availability.
		// "Working routed capacity": in the endpoint set AND able to answer.
		// Deliberately not v.routed() alone — a broken instance is published
		// (the store still says Running) but its container is dead, so
		// retiring it costs no real requests and is exactly what repair is
		// for. Deliberately not serving() either, which is the planner's own
		// definition and so cannot catch a bug in it: this counts instances
		// inside the minimum-ready window, which ARE taking traffic.
		working := func(v *instanceView) bool {
			return v.Ready && !v.Terminating && v.Class != instancectl.CompatBroken
		}
		routedBefore, retiredRouted := 0, 0
		for i := range insts {
			v := &insts[i]
			if working(v) {
				routedBefore++
				if retiredIDs[v.Instance.ID] {
					retiredRouted++
				}
			}
		}
		if routedBefore >= floor {
			assert.GreaterOrEqualf(t, routedBefore-retiredRouted, floor,
				"trial %d: plan removed %d of %d routed instances, dropping traffic-carrying capacity below %d\n  in:  %s\n  plan: create=%d retire=%v",
				trial, retiredRouted, routedBefore, floor, dumpViews(insts), p.Create, retireNames(p))
		}

		// No instance may be both retired and repaired.
		for _, r := range p.Repair {
			assert.Falsef(t, retiredIDs[r.ID], "trial %d: %s is both retired and repaired", trial, r.ID)
		}

		// An instance already tearing down must never be retired again.
		for i := range insts {
			v := &insts[i]
			if v.Terminating {
				assert.Falsef(t, retiredIDs[v.Instance.ID],
					"trial %d: %s is already Terminating and must not be torn down twice", trial, v.Instance.Name)
			}
		}
	}
}

type planCounts struct{ available, outdated int }

func snapshotCounts(vs []instanceView) planCounts {
	var c planCounts
	for i := range vs {
		v := &vs[i]
		if v.serving() {
			c.available++
		}
		if v.Class == instancectl.CompatOutdated && !v.Terminating {
			c.outdated++
		}
	}
	return c
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func dumpViews(vs []instanceView) string {
	out := ""
	for _, v := range vs {
		cls := "OK"
		switch v.Class {
		case instancectl.CompatOutdated:
			cls = "OUTDATED"
		case instancectl.CompatBroken:
			cls = "BROKEN"
		}
		out += fmt.Sprintf("[%s %s avail=%t] ", v.Instance.Name, cls, v.Available)
	}
	return out
}

// CONVERGENCE — the property that matters most and was missing.
//
// Everything above is single-tick: a planner that returns Holding forever
// satisfies every one of those assertions. Livelock is this feature's headline
// risk (an update that never finishes is worse than one that fails loudly), so
// drive the plan in a loop against a simple simulator and assert it actually
// terminates.
func TestPlanUpdate_Property_AlwaysConverges(t *testing.T) {
	rng := rand.New(rand.NewSource(20260820))

	for trial := 0; trial < 500; trial++ {
		scale := 1 + rng.Intn(5)
		params := surgeable()
		switch rng.Intn(3) {
		case 1:
			params = exclusive()
		case 2:
			params = types.UpdateParams{Type: types.UpdateRecreate, Extra: 0, Dip: scale}
		}

		// Start with a full complement of outdated instances, as a template
		// change produces.
		insts := make([]instanceView, 0, scale)
		for i := 0; i < scale; i++ {
			insts = append(insts, view(fmt.Sprintf("old%d", i), instancectl.CompatOutdated, true, 100-i))
		}

		const maxTicks = 200
		converged, next := false, 0
		for tick := 0; tick < maxTicks; tick++ {
			p := planUpdate(updateInput{Scale: scale, Params: params, Instances: insts, Now: planBase})

			// Apply the plan: drop retired and repaired, add replacements.
			gone := map[string]bool{}
			for _, r := range p.Retire {
				gone[r.ID] = true
			}
			for _, r := range p.Repair {
				gone[r.ID] = true
			}
			remaining := make([]instanceView, 0, len(insts))
			for i := range insts {
				if !gone[insts[i].Instance.ID] {
					remaining = append(remaining, insts[i])
				}
			}
			// A replacement becomes available on the following tick, which is
			// the readiness gate the real reconciler waits on.
			for i := range remaining {
				if remaining[i].Class == instancectl.CompatOK {
					remaining[i].Available = true
					remaining[i].Running = true
					remaining[i].Ready = true
				}
			}
			for i := 0; i < p.Create+len(p.Repair); i++ {
				v := view(fmt.Sprintf("new%d", next), instancectl.CompatOK, false, 0)
				v.Running, v.Ready = true, true // Running immediately; not yet past minReady
				next++
				remaining = append(remaining, v)
			}
			insts = remaining

			outdated := 0
			for i := range insts {
				if insts[i].Class == instancectl.CompatOutdated {
					outdated++
				}
			}
			if outdated == 0 && len(insts) == scale {
				converged = true
				break
			}
		}

		assert.Truef(t, converged,
			"trial %d: update never converged in %d ticks (scale=%d extra=%d dip=%d type=%s); final: %s",
			trial, maxTicks, scale, params.Extra, params.Dip, params.Type, dumpViews(insts))
	}
}

// stoppingView is an instance whose record still says Running while runed
// stops its container.
func stoppingView(name string, ageSeconds int) instanceView {
	inst := &types.Instance{ID: name, Name: name, Status: types.InstanceStatusRunning,
		CreatedAt: planBase.Add(-time.Duration(ageSeconds) * time.Second)}
	return newInstanceView(inst, instancectl.CompatStopping, 0, planBase)
}

// One that is being stopped is one of those that go: no healthy one goes too.
func TestPlanUpdate_ScaleDownCountsOneBeingStoppedAsGone(t *testing.T) {
	insts := []instanceView{view("A", instancectl.CompatOK, true, 40), stoppingView("B", 10)}
	p := planUpdate(updateInput{Scale: 1, Params: surgeable(), Instances: insts, Now: planBase})
	assert.Empty(t, p.Retire)
	assert.Zero(t, p.Create)
}

// Nor does it serve during an update: the only one that does stays until its
// replacement is ready.
func TestPlanUpdate_OneBeingStoppedIsNotAvailable(t *testing.T) {
	insts := []instanceView{view("A", instancectl.CompatOutdated, true, 40), stoppingView("B", 10)}
	p := planUpdate(updateInput{Scale: 2, Params: exclusive(), Instances: insts, Now: planBase})
	assert.NotContains(t, retireNames(p), "A")
}
