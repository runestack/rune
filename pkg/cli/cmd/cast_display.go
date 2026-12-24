package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/release"
	"golang.org/x/term"
)

// runWithSpinner lives in wait_render.go, alongside phaseRenderer and the
// shared spinner primitive both build on.

// planActionGlyph maps a plan action to its terraform-style glyph + label.
// Prune is destructive and is flagged as such in the block.
func planActionGlyph(action string) (glyph, label string, destructive bool) {
	switch action {
	case "create":
		return "+", "create", false
	case "update":
		return "~", "update", false
	case "prune":
		return "-", "prune", true
	case "adopt":
		return "↪", "adopt", false
	case "reference":
		return "=", "reference", false
	default:
		return "?", action, false
	}
}

// planActionOrder is the display order of action groups in the plan block.
var planActionOrder = []string{"create", "update", "prune", "adopt", "reference"}

// renderPlanBlock prints the terraform-style plan block (C5): grouped counts
// with per-resource lines, prune flagged as destructive. Returns whether the
// plan contains any destructive (prune) change.
func renderPlanBlock(w io.Writer, releaseName, namespace string, revision int, plan *client.Plan) bool {
	byAction := map[string][]string{}
	for _, ch := range plan.Changes {
		ref := fmt.Sprintf("%s/%s", strings.TrimSuffix(ch.ResourceType, "_class")+classSuffix(ch.ResourceType), ch.Name)
		if ch.Owner != "" {
			ref += " from release " + ch.Owner
		}
		byAction[ch.Action] = append(byAction[ch.Action], ref)
	}

	header := fmt.Sprintf("Release %q", releaseName)
	if revision > 0 {
		header += fmt.Sprintf(" → revision %d", revision)
	}
	header += fmt.Sprintf("   (namespace: %s)", namespace)
	fmt.Fprintln(w, format.Header("%s", header))

	destructive := false
	for _, action := range planActionOrder {
		refs := byAction[action]
		glyph, label, isDestructive := planActionGlyph(action)
		count := len(refs)
		sort.Strings(refs)
		detail := ""
		if count > 0 {
			detail = "  (" + strings.Join(refs, ", ") + ")"
		}
		line := fmt.Sprintf("  %s %-9s %d%s", glyph, label, count, detail)
		switch {
		case isDestructive && count > 0:
			destructive = true
			fmt.Fprintln(w, format.Warning("%s        ⚠ destructive", line))
		case action == "create" && count > 0:
			fmt.Fprintln(w, format.Success("%s", line))
		default:
			fmt.Fprintln(w, line)
		}
	}

	// Say why a plan can't be applied, which --adopt may solve.
	if !plan.Applyable {
		fmt.Fprintln(w)
		fmt.Fprintln(w, format.Error("Plan has conflicts:"))
		for _, ch := range plan.Changes {
			if ch.Conflict != "" {
				fmt.Fprintf(w, "  - %s/%s: %s\n", ch.ResourceType, ch.Name, ch.Conflict)
			}
		}
		if adoptHelps(plan) {
			fmt.Fprintln(w, "  pass --adopt to take ownership.")
		}
	}
	// Per-change notes (e.g. that a secret prune would be refused while the key
	// is unusable) belong in the preview too, not only in the applied summary —
	// otherwise a dry run, the confirm screen and the rollback preview don't show
	// that the cast will be refused.
	printPlanNotes(w, plan)
	return destructive
}

// usedVolumeError is the error for a plan that is refused because it drops
// a volume that a service needs, or nil. It has the reason only if the plan
// itself isn't shown.
func usedVolumeError(plan *client.Plan, shown bool) error {
	for _, ch := range plan.Changes {
		if ch.Action != string(release.ActionPrune) || ch.Conflict == "" {
			continue
		}
		if shown {
			return fmt.Errorf("%w: %s/%s", release.ErrVolumeInUse, ch.Namespace, ch.Name)
		}
		return fmt.Errorf("%w: %s/%s: %s", release.ErrVolumeInUse, ch.Namespace, ch.Name, ch.Conflict)
	}
	return nil
}

// castRefusal says why a cast with this plan would be refused, or is nil. A plan
// that has to be confirmed isn't refused.
func castRefusal(plan *client.Plan, opts *castOptions, releaseName string) error {
	if err := usedVolumeError(plan, !opts.outputJSON); err != nil {
		return err
	}
	if opts.detach && planHasPrune(plan) {
		return fmt.Errorf("--detach is not allowed: this plan prunes resources (detach is create/update-only)\n"+
			"hint: drop --detach to apply the destructive plan, or run 'rune release diff %s' to inspect it", releaseName)
	}
	if !plan.Applyable {
		return errors.New("plan has unresolved ownership conflicts; pass --adopt to take ownership")
	}
	if !opts.move {
		if err := refuseMove(plan, opts.overrideNamespace); err != nil {
			return err
		}
	}
	return refuseKeyBlockedSecretPrune(plan)
}

// adoptHelps reports whether --adopt resolves any of the conflicts.
func adoptHelps(plan *client.Plan) bool {
	return slices.ContainsFunc(plan.Changes, func(ch client.PlannedChange) bool {
		return ch.Conflict != "" && ch.Action != string(release.ActionPrune)
	})
}

// printPlanNotes prints the server's caveats about applied changes: parts of
// an update that running instances only pick up later, or never.
func printPlanNotes(w io.Writer, plan *client.Plan) {
	if plan == nil {
		return
	}
	printed := false
	for _, ch := range plan.Changes {
		for _, n := range ch.Notes {
			if !printed {
				fmt.Fprintln(w)
				printed = true
			}
			// Qualify with the namespace so two same-named resources in different
			// namespaces (e.g. a "creds" secret in each) don't read alike.
			ref := ch.ResourceType + "/" + ch.Name
			if ch.Namespace != "" {
				ref = ch.ResourceType + " " + ch.Namespace + "/" + ch.Name
			}
			fmt.Fprintf(w, "  %s %s: %s\n", format.Dim("⚠"), ref, n)
		}
	}
}

// withoutNotes returns plan without the notes that shown, an earlier version of
// it, already had.
func withoutNotes(plan, shown *client.Plan) *client.Plan {
	if plan == nil || shown == nil {
		return plan
	}
	seen := map[string]bool{}
	for _, ch := range shown.Changes {
		for _, n := range ch.Notes {
			seen[ch.ResourceType+"/"+ch.Namespace+"/"+ch.Name+"/"+n] = true
		}
	}
	out := *plan
	out.Changes = slices.Clone(plan.Changes)
	for i, ch := range out.Changes {
		out.Changes[i].Notes = slices.DeleteFunc(slices.Clone(ch.Notes), func(n string) bool {
			return seen[ch.ResourceType+"/"+ch.Namespace+"/"+ch.Name+"/"+n]
		})
	}
	return &out
}

// classSuffix preserves "storageclass" display for the storage_class type.
func classSuffix(rt string) string {
	if rt == "storage_class" {
		return "class"
	}
	return ""
}

// planHasConfirmable reports whether a plan contains changes that require an
// explicit confirm before applying: a prune, an adopt, or the end of keeping a
// volume (C5).
func planHasConfirmable(plan *client.Plan) bool {
	for _, ch := range plan.Changes {
		if ch.Action == "prune" || ch.Action == "adopt" {
			return true
		}
	}
	return planEndsKeep(plan)
}

// planEndsKeep reports whether the plan takes volumes into use that someone chose
// to keep, so that deleting the release can destroy them again.
func planEndsKeep(plan *client.Plan) bool {
	return slices.ContainsFunc(plan.Changes, func(ch client.PlannedChange) bool { return len(ch.EndsKeep) > 0 })
}

// planHasPrune reports whether the plan prunes anything (destructive).
func planHasPrune(plan *client.Plan) bool {
	for _, ch := range plan.Changes {
		if ch.Action == "prune" {
			return true
		}
	}
	return false
}

// showNewPlan shows what spec would do now, after a cast was refused because
// the plan had changed.
func showNewPlan(w io.Writer, rcl *client.ReleaseClient, spec release.ReleaseSpec) {
	plan, err := rcl.PlanSpec(spec)
	if err != nil {
		fmt.Fprintf(w, "\nCouldn't get the new plan: %v\n", err)
		return
	}
	fmt.Fprintln(w, "\nThe plan is now:")
	renderPlanBlock(w, spec.Name, spec.Namespace, 0, plan)
	fmt.Fprintln(w)
}

// confirmApply prompts the operator to confirm a plan before applying. It is
// skipped (returns true) when --yes is set, or when the plan needs no
// confirmation. A detached cast can't prune, so it asks only about kept volumes.
func confirmApply(plan *client.Plan, opts *castOptions) (bool, error) {
	if opts.yes || opts.detach && !planEndsKeep(plan) {
		return true, nil
	}
	if !planHasConfirmable(plan) {
		return true, nil
	}
	// Non-interactive (CI / piped): refuse rather than hang, since the plan is
	// destructive and we have no way to ask.
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false, fmt.Errorf("plan requires confirmation (it prunes or adopts resources, or uses volumes that were kept) but stdin is not a terminal; re-run with --yes to proceed")
	}
	fmt.Fprint(os.Stderr, "\nApply this plan? Only 'yes' will be accepted: ")
	line, err := readLine(os.Stdin)
	if err != nil && err != io.EOF {
		return false, err
	}
	return strings.TrimSpace(strings.ToLower(line)) == "yes", nil
}

// castJSONOutput is the structured --output json payload: the plan plus the
// applied result (C5, table-stakes for CI / the dashboard).
type castJSONOutput struct {
	Release   string             `json:"release"`
	Namespace string             `json:"namespace"`
	Revision  int                `json:"revision,omitempty"`
	Status    string             `json:"status,omitempty"`
	DryRun    bool               `json:"dryRun"`
	Applyable bool               `json:"applyable"`
	Refused   string             `json:"refused,omitempty"` // why it isn't applyable
	Plan      []castJSONChange   `json:"plan"`
	Counts    map[string]int     `json:"counts"`
	Owns      []castJSONResource `json:"owns,omitempty"`
	Warnings  []string           `json:"warnings,omitempty"`
}

type castJSONChange struct {
	Action       string `json:"action"`
	ResourceType string `json:"resourceType"`
	Namespace    string `json:"namespace"`
	Name         string `json:"name"`
	Conflict     string `json:"conflict,omitempty"`
	Owner        string `json:"owner,omitempty"`
	// EndsKeep names the volumes that are no longer kept after this.
	EndsKeep []string `json:"endsKeep,omitempty"`
	Notes    []string `json:"notes,omitempty"`
}

type castJSONResource struct {
	ResourceType string `json:"resourceType"`
	Namespace    string `json:"namespace"`
	Name         string `json:"name"`
}

// buildCastJSON assembles the structured output from a plan and (optional)
// applied release.
func buildCastJSON(releaseName, namespace string, dryRun bool, plan *client.Plan, rel *castReleaseResult) castJSONOutput {
	out := castJSONOutput{
		Release:   releaseName,
		Namespace: namespace,
		DryRun:    dryRun,
		Counts:    map[string]int{},
	}
	if plan != nil {
		out.Applyable = plan.Applyable
		for _, ch := range plan.Changes {
			var ends []string
			for _, v := range ch.EndsKeep {
				ends = append(ends, v.Namespace+"/"+v.Name)
			}
			out.Plan = append(out.Plan, castJSONChange{
				Action:       ch.Action,
				ResourceType: ch.ResourceType,
				Namespace:    ch.Namespace,
				Name:         ch.Name,
				Conflict:     ch.Conflict,
				Owner:        ch.Owner,
				EndsKeep:     ends,
				Notes:        ch.Notes,
			})
			out.Counts[ch.Action]++
		}
	}
	if rel != nil {
		out.Revision = rel.Revision
		out.Status = rel.Status
		for _, o := range rel.Owns {
			out.Owns = append(out.Owns, castJSONResource{
				ResourceType: o.ResourceType,
				Namespace:    o.Namespace,
				Name:         o.Name,
			})
		}
	}
	return out
}

// castReleaseResult is a render-friendly projection of the applied Release used
// by the JSON output (kept decoupled from types.Release to avoid importing it
// here).
type castReleaseResult struct {
	Revision int
	Status   string
	Owns     []castJSONResource
}

// writeDryRunJSON fails if the cast would be refused, as a dry run without JSON does.
func writeDryRunJSON(out castJSONOutput, refused error) error {
	if refused != nil {
		out.Applyable, out.Refused = false, refused.Error()
	}
	if err := writeCastJSON(out); err != nil || refused == nil {
		return err
	}
	return errors.New("") // printed after the JSON, which has the reason
}

// writeCastJSON emits the structured output to stdout.
func writeCastJSON(out castJSONOutput) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
