package cmd

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	"github.com/spf13/cobra"
)

// newReleaseCmd builds the `rune release` command group — the operator surface
// for stateful runeset releases (RUNESET_STATEFUL_RELEASES.md): list, get
// (status), history, diff, delete (uninstall), and rollback.
//
// The install/upgrade path (`rune cast --release X`) is intentionally NOT here;
// it lands with the cast UX refactor PR. This tree covers everything you do to
// an *existing* release.
func newReleaseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "release",
		Aliases: []string{"releases"},
		Short:   "Manage stateful runeset releases (list, status, history, diff, cancel, delete, rollback)",
	}
	cmd.AddCommand(newReleaseListCmd())
	cmd.AddCommand(newReleaseGetCmd())
	cmd.AddCommand(newReleaseHistoryCmd())
	cmd.AddCommand(newReleaseDiffCmd())
	cmd.AddCommand(newReleaseCancelCmd())
	cmd.AddCommand(newReleaseDeleteCmd())
	cmd.AddCommand(newReleaseRollbackCmd())
	return cmd
}

func addReleaseNamespaceFlag(cmd *cobra.Command, ns *string) {
	cmd.Flags().StringVarP(ns, "namespace", "n", "", "Namespace (default: the context's default namespace, else \"default\")")
	cmd.PreRun = func(*cobra.Command, []string) { *ns = releaseNamespace(*ns) }
}

// releaseNamespace is where cast puts a release, and the release commands look
// for it: the namespace given, else the context's default, else "default".
func releaseNamespace(given string) string {
	return utils.PickFirstNonEmpty(effectiveCmdNS(given), "default")
}

func addReleaseOutputFlag(cmd *cobra.Command, out *string) {
	cmd.Flags().StringVarP(out, "output", "o", "table", "Output format: table|json|yaml")
}

// --- list ---

func newReleaseListCmd() *cobra.Command {
	var ns, format string
	var allNamespaces, includeUninstalled bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List releases with revision, status, and resource counts",
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			listNS := ns
			if allNamespaces {
				listNS = ""
			}
			rels, err := client.NewReleaseClient(api).ListReleases(listNS, includeUninstalled)
			if err != nil {
				return err
			}
			return renderReleaseList(rels, format)
		},
	}
	addReleaseNamespaceFlag(cmd, &ns)
	addReleaseOutputFlag(cmd, &format)
	cmd.Flags().BoolVarP(&allNamespaces, "all-namespaces", "A", false, "List releases across all namespaces")
	cmd.Flags().BoolVar(&includeUninstalled, "all", false, "Include uninstalled (tombstone) releases")
	return cmd
}

// --- get (alias: status) ---

func newReleaseGetCmd() *cobra.Command {
	var ns, format string
	cmd := &cobra.Command{
		Use:     "get <name>",
		Aliases: []string{"status"},
		Short:   "Show a release: owned resources, revision, and status",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			rel, strays, err := client.NewReleaseClient(api).GetReleaseWithStrays(ns, args[0])
			if err != nil {
				return err
			}
			return renderRelease(cmd.OutOrStdout(), rel, strays, format)
		},
	}
	addReleaseNamespaceFlag(cmd, &ns)
	addReleaseOutputFlag(cmd, &format)
	return cmd
}

// --- history ---

func newReleaseHistoryCmd() *cobra.Command {
	var ns, format string
	cmd := &cobra.Command{
		Use:   "history <name>",
		Short: "Show the revision log of a release",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			revs, err := client.NewReleaseClient(api).History(ns, args[0])
			if err != nil {
				return err
			}
			return renderReleaseHistory(revs, format)
		},
	}
	addReleaseNamespaceFlag(cmd, &ns)
	addReleaseOutputFlag(cmd, &format)
	return cmd
}

// --- diff (Plan / dry-run reconcile) ---

func newReleaseDiffCmd() *cobra.Command {
	var ns, format string
	cmd := &cobra.Command{
		Use:   "diff <name>",
		Short: "Dry-run reconcile: what a re-cast would create/update/prune",
		Long: `Diff computes the reconcile plan for a release without applying it.

It compares the release's currently-owned resource set against live state and
reports the create/update/prune/adopt/reference actions a re-cast would take.

Note: until the cast UX PR lands, diff plans against the release's *recorded*
owned set (the render-from-source path arrives with that PR), so for a steady
release it typically shows updates with no prunes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			rc := client.NewReleaseClient(api)
			rel, err := rc.GetRelease(ns, args[0])
			if err != nil {
				return err
			}
			plan, err := rc.Diff(ns, args[0], rel.Owns)
			if err != nil {
				return err
			}
			return renderReleasePlan(plan, format)
		},
	}
	addReleaseNamespaceFlag(cmd, &ns)
	addReleaseOutputFlag(cmd, &format)
	return cmd
}

// --- delete (alias: uninstall) ---

// cancelTimeout is ample for a step to notice the cancel and for a usual
// rollback. A slow one can go on until release.CleanupTimeout after the cast's
// own deadline, which is longer than anyone wants to look at a spinner.
const cancelTimeout = 5 * time.Minute

func newReleaseCancelCmd() *cobra.Command {
	var ns string
	var revision int
	cmd := &cobra.Command{
		Use:   "cancel <name>",
		Short: "Stop a cast of a release that is in progress",
		Long: `Cancel stops the cast of a release that is still in progress, for example one with
--detach whose service never gets ready. It works wherever the cast was started.

The release is recorded as failed. With 'rune cast --atomic', the cast's changes are
rolled back, and cancel waits for that; pressing Ctrl-C meanwhile doesn't stop the
rollback. Otherwise, what the cast already applied stays.

It needs the same permissions as the cast. An uninstall can't be cancelled.`,
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			name := args[0]
			if revision < 0 {
				return fmt.Errorf("--revision must be positive")
			}
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			rcl := client.NewReleaseClient(api)
			var done *client.CancelledCast
			err = runWithSpinner("Cancelling…", func() (err error) {
				done, err = rcl.CancelRelease(ns, name, revision, cancelTimeout)
				return err
			})
			if err != nil {
				return err
			}
			fmt.Println(cancelledMessage(ns, name, done, func() []releaseRevision { return readRevisions(rcl, ns, name) }))
			return nil
		},
	}
	addReleaseNamespaceFlag(cmd, &ns)
	cmd.Flags().IntVar(&revision, "revision", 0, "Cancel only the cast of this revision (default: whichever is in progress)")
	return cmd
}

// readRevisions returns nil if it can't: the cast is cancelled either way.
func readRevisions(rcl *client.ReleaseClient, ns, name string) []releaseRevision {
	current, err := rcl.GetRelease(ns, name)
	if err != nil {
		return nil
	}
	history, err := rcl.History(ns, name)
	if err != nil {
		return nil
	}
	return releaseRevisions(current, history)
}

func cancelledMessage(ns, name string, done *client.CancelledCast, revisions func() []releaseRevision) string {
	msg := fmt.Sprintf("Cancelled revision %d of %s/%s. ", done.Revision, ns, name)
	switch {
	case done.Unrecorded:
		return msg + "It had changed nothing yet."
	case done.RolledBack:
		return msg + "Its changes were rolled back."
	}
	msg += "What it had already applied stays. Cast again"
	before, first := deployedBefore(revisions(), done.Revision)
	switch {
	case first:
		msg += fmt.Sprintf(", or remove the release and everything in it with `rune release delete %s -n %s`", name, ns)
	case before == nil:
	case checkReproducible(*before) != nil:
		msg += fmt.Sprintf(", or go back by casting the version of revision %d again", before.number)
	default:
		// With --to, as rollback skips a revision with the same contents.
		msg += fmt.Sprintf(", or go back with `rune release rollback %s -n %s --to %d`", name, ns, before.number)
	}
	return msg + "."
}

// deployedBefore returns the last revision deployed before the given one, if the
// release wasn't uninstalled since. first means that there never was one; with
// neither, that isn't known.
func deployedBefore(revs []releaseRevision, revision int) (before *releaseRevision, first bool) {
	next := revision
	for i := range revs {
		rev := &revs[i]
		if rev.number > next {
			continue
		}
		if rev.number != next {
			return nil, false // the history has a gap
		}
		next--
		switch {
		case rev.final.Status == types.ReleaseStatusUninstalled || rev.final.Status == types.ReleaseStatusUninstalling:
			return nil, false
		case rev.deployed:
			return rev, false
		}
	}
	return nil, next == 0
}

func newReleaseDeleteCmd() *cobra.Command {
	var ns string
	var keepVolumes, purge, yes bool
	cmd := &cobra.Command{
		Use:     "delete <name>",
		Aliases: []string{"uninstall"},
		Short:   "Uninstall a release and its owned resources",
		Long: `Delete uninstalls a release: it removes every resource the release owns, in
reverse dependency order, then keeps a soft 'uninstalled' tombstone record by
default (Decision D4) so the release stays visible in 'release list --all' and
can be reinstalled or rolled back.

  --keep-volumes  keep all of the release's volumes with their data, whatever
                  their reclaimPolicy. They stay until a cast with them, or
                  with the service that made them, is deployed, or until
                  'rune volume delete'. If a delete was interrupted, repeat it
                  with this flag to keep what is left
  --purge         remove the release record entirely (forget it)

Referenced shared kinds (StorageClass, Namespace) are never deleted (D2).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if !yes {
				verb := "Uninstall"
				if purge {
					verb = "Uninstall and purge"
				}
				fmt.Fprintf(os.Stderr, "%s release %s/%s? Pass --yes to confirm.\n", verb, ns, name)
				return fmt.Errorf("aborted: confirmation required")
			}
			api, err := newAPIClient("", "")
			if err != nil {
				return err
			}
			defer api.Close()
			kept, marked, err := client.NewReleaseClient(api).DeleteRelease(ns, name, keepVolumes, purge)
			if err != nil {
				return err
			}
			if purge {
				fmt.Printf("Release %s/%s uninstalled and purged\n", ns, name)
			} else {
				fmt.Printf("Release %s/%s uninstalled (tombstone retained; use --purge to forget)\n", ns, name)
			}
			printKeptVolumes(os.Stdout, kept, marked)
			return nil
		},
	}
	addReleaseNamespaceFlag(cmd, &ns)
	cmd.Flags().BoolVar(&keepVolumes, "keep-volumes", false, "Keep the release's volumes with their data, whatever their reclaimPolicy")
	cmd.Flags().BoolVar(&purge, "purge", false, "Remove the release record entirely")
	cmd.Flags().BoolVar(&yes, "yes", false, "Confirm destructive operation")
	return cmd
}

// printKeptVolumes names the volumes that a delete left. marked says if it was
// told to keep all, and would name them.
func printKeptVolumes(w io.Writer, kept []*types.Volume, marked bool) {
	if len(kept) == 0 {
		if marked {
			fmt.Fprintln(w, "It had no volumes to keep.")
		}
		return
	}
	var ends, stays []*types.Volume
	for _, v := range kept {
		if v.Kept.Stays() {
			stays = append(stays, v)
		} else {
			ends = append(ends, v)
		}
	}
	listKeptVolumes(w, "These volumes are kept, with their data, until a cast with them, or with the service that made them, is deployed or you delete them with 'rune volume delete':", ends)
	listKeptVolumes(w, "These volumes are kept, as they had data from before. No cast ends that while their reclaimPolicy is delete. Set it to retain and cast, or delete them with 'rune volume delete':", stays)
}

func listKeptVolumes(w io.Writer, title string, vols []*types.Volume) {
	if len(vols) == 0 {
		return
	}
	fmt.Fprintln(w, title)
	for _, v := range vols {
		size := ""
		if v.Size != "" {
			size = v.Size + ", "
		}
		fmt.Fprintf(w, "  - %s (%skept since %s)\n", v, size, v.Kept.SinceText())
	}
}

// --- rollback (wired to the server stub) ---

func newReleaseRollbackCmd() *cobra.Command {
	var ns string
	var revision int
	var yes, dryRun, move bool
	cmd := &cobra.Command{
		Use:   "rollback <name>",
		Short: "Cast an earlier revision of a release again",
		Long: `Rollback casts an earlier revision of a release again, as a new revision.

Without --to it picks the last revision deployed before the current one. If the
current revision is itself a rollback, it counts back from the one that restored.

It fetches the revision's package again and renders it with the values recorded
at the time. If the result isn't exactly what that revision deployed, for example
because the package was rebuilt at the same path, it refuses and changes nothing.
Revisions cast from a directory or loose files can't be rolled back to. In both
cases, cast the old version again instead.

The release's secrets go back too. A secret built from others outside the release
gets their current values.

It shows the plan, and asks first if that would prune anything. With --dry-run it
stops there.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := &castOptions{yes: yes, dryRun: dryRun, move: move}
			opts.namespace = ns
			// Matches the cast default; must outlast the update stall
			// deadline or a rollback's own rolling update is cut short.
			opts.timeoutStr = "15m"
			return runReleaseRollback(ns, args[0], revision, opts)
		},
	}
	addReleaseNamespaceFlag(cmd, &ns)
	cmd.Flags().IntVar(&revision, "to", 0, "Revision to roll back to (default: the last one deployed before the current one)")
	cmd.Flags().BoolVar(&yes, "yes", false, "Skip the confirmation prompt for plans that prune")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Show what would be rolled back, without doing it")
	cmd.Flags().BoolVar(&move, "move", false, "Let resources move to another namespace: the old ones are deleted, and their data isn't moved")
	return cmd
}

// --- rendering ---

func renderReleaseList(rels []*types.Release, format string) error {
	switch strings.ToLower(format) {
	case "json":
		return writeJSON(releaseListView(rels))
	case "yaml":
		return writeYAML(releaseListView(rels))
	case "", "table":
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "NAMESPACE\tNAME\tREVISION\tSTATUS\tRESOURCES\tUPDATED")
		for _, r := range rels {
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%d\t%s\n",
				r.Namespace, r.Name, r.Revision, r.Status, len(r.Owns), formatTime(r.UpdatedAt))
		}
		return w.Flush()
	default:
		return fmt.Errorf("unknown output format: %s", format)
	}
}

// printRefs prints refs under title, or nothing if there are none.
func printRefs(w io.Writer, title string, refs []types.OwnerRef) {
	if title != "" && len(refs) > 0 {
		fmt.Fprintln(w, title)
	}
	for _, ref := range refs {
		fmt.Fprintf(w, "  %s\t%s/%s\n", ref.ResourceType, ref.Namespace, ref.Name)
	}
}

func renderRelease(out io.Writer, rel *types.Release, strays []types.OwnerRef, format string) error {
	if rel == nil {
		return fmt.Errorf("nil release")
	}
	view := releaseView(rel)
	view["strays"] = strays
	switch strings.ToLower(format) {
	case "json":
		return writeJSON(view)
	case "yaml":
		return writeYAML(view)
	case "", "table":
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintf(w, "Namespace:\t%s\n", rel.Namespace)
		fmt.Fprintf(w, "Name:\t%s\n", rel.Name)
		fmt.Fprintf(w, "Status:\t%s\n", rel.Status)
		fmt.Fprintf(w, "Revision:\t%d\n", rel.Revision)
		if rel.Source.Type != "" || rel.Source.Location != "" {
			fmt.Fprintf(w, "Source:\t%s %s\n", rel.Source.Type, rel.Source.Location)
		}
		fmt.Fprintf(w, "Created:\t%s\n", formatTime(rel.CreatedAt))
		fmt.Fprintf(w, "Updated:\t%s\n", formatTime(rel.UpdatedAt))
		fmt.Fprintln(w, "Owns:")
		printRefs(w, "", rel.Owns)
		printRefs(w, "Waiting to be pruned (by the next cast or uninstall):", rel.PendingPrune)
		printRefs(w, "Marked as this release's, but no cast or delete of it will remove them. Delete them yourself if nothing needs them:", strays)
		printRefs(w, "References:", rel.References)
		return w.Flush()
	default:
		return fmt.Errorf("unknown output format: %s", format)
	}
}

func renderReleaseHistory(revs []*types.Release, format string) error {
	switch strings.ToLower(format) {
	case "json":
		return writeJSON(releaseListView(revs))
	case "yaml":
		return writeYAML(releaseListView(revs))
	case "", "table":
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "REVISION\tSTATUS\tRESOURCES\tUPDATED\tROLLBACK OF")
		for _, r := range revs {
			rollbackOf := "-"
			if r.RollbackOf != 0 {
				rollbackOf = strconv.Itoa(r.RollbackOf)
			}
			fmt.Fprintf(w, "%d\t%s\t%d\t%s\t%s\n", r.Revision, r.Status, len(r.Owns), formatTime(r.UpdatedAt), rollbackOf)
		}
		return w.Flush()
	default:
		return fmt.Errorf("unknown output format: %s", format)
	}
}

func renderReleasePlan(plan *client.Plan, format string) error {
	if plan == nil {
		return fmt.Errorf("nil plan")
	}
	switch strings.ToLower(format) {
	case "json":
		return writeJSON(plan)
	case "yaml":
		return writeYAML(plan)
	case "", "table":
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "ACTION\tRESOURCE\tCONFLICT")
		for _, ch := range plan.Changes {
			ref := fmt.Sprintf("%s/%s/%s", ch.ResourceType, ch.Namespace, ch.Name)
			fmt.Fprintf(w, "%s\t%s\t%s\n", ch.Action, ref, ch.Conflict)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if adoptHelps(plan) {
			fmt.Fprintln(os.Stderr, "\nPlan has conflicts; pass --adopt on cast to take ownership.")
		}
		return nil
	default:
		return fmt.Errorf("unknown output format: %s", format)
	}
}

func releaseView(rel *types.Release) map[string]interface{} {
	return map[string]interface{}{
		"namespace":    rel.Namespace,
		"name":         rel.Name,
		"status":       rel.Status,
		"revision":     rel.Revision,
		"rollbackOf":   rel.RollbackOf,
		"source":       rel.Source,
		"owns":         rel.Owns,
		"pendingPrune": rel.PendingPrune,
		"references":   rel.References,
		"createdAt":    rel.CreatedAt,
		"updatedAt":    rel.UpdatedAt,
	}
}

func releaseListView(rels []*types.Release) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, len(rels))
	for _, r := range rels {
		out = append(out, releaseView(r))
	}
	return out
}
