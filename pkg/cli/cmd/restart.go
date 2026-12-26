package cmd

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/cli/format"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	"github.com/spf13/cobra"
)

var (
	restartNamespace  string
	restartDetach     bool
	restartTimeout    time.Duration
	restartClientAddr string
)

// restartCmd represents the restart command (in-place service restart).
var restartCmd = &cobra.Command{
	Use:   "restart <service-name>",
	Short: "Restart a service by replacing every instance in place",
	Long: `Restart a service by replacing every instance with a fresh one at the
current spec. The desired scale never dips through zero — the server stamps a
new template generation and the reconciler swaps the instances. Restarting a
stopped service starts it at its last non-zero scale.`,
	Args: cobra.ExactArgs(1),
	RunE: runRestart,
}

func init() {
	rootCmd.AddCommand(restartCmd)

	restartCmd.Flags().StringVarP(&restartNamespace, "namespace", "n", "default", "Namespace of the service")
	restartCmd.Flags().BoolVarP(&restartDetach, "detach", "d", false, "Don't wait for the restart to complete (fire-and-forget)")
	restartCmd.Flags().DurationVar(&restartTimeout, "timeout", 10*time.Minute, "How long to wait for all instances to be replaced and Running")
	restartCmd.Flags().StringVar(&restartClientAddr, "api-server", "", "Address of the API server")
}

func runRestart(cmd *cobra.Command, args []string) error {
	serviceName := args[0]

	apiClient, err := newAPIClient(restartClientAddr, "")
	if err != nil {
		return fmt.Errorf("failed to connect to API server: %w", err)
	}
	defer apiClient.Close()

	svcClient := client.NewServiceClient(apiClient)

	// One atomic server-side operation: the service's template generation is
	// stamped and the reconciler replaces every instance (issue #140). No
	// client-side drain/scale choreography — nothing to race, nothing to
	// strand at scale 0.
	templateGen, scale, err := svcClient.RestartService(restartNamespace, serviceName)
	if err != nil {
		return fmt.Errorf("failed to restart service: %w", err)
	}

	fmt.Printf("↻ Restarting %s in %s (replacing %d instance(s) in place)\n",
		format.Highlight("%s", serviceName),
		format.Highlight("%s", restartNamespace),
		scale)

	if restartDetach {
		fmt.Printf("  %s detached (use `rune get instances -n %s` to watch the replacement)\n",
			format.Dim("→"), restartNamespace)
		return nil
	}

	// Same progress display as scale/stop: the renderer owns the phase line
	// and its terminal ✓/✗, so all three commands read identically.
	renderer := newPhaseRenderer("Restarting", scale)
	return waitForRestartComplete(apiClient, serviceName, restartNamespace, templateGen, scale, restartTimeout, renderer)
}

// waitForRestartComplete polls the instance list until the restart has
// converged: exactly `scale` live instances, every one of them created at (or
// after) the stamped template generation, and every one Running. Old-template
// instances draining away show up as either stale-generation or Terminating,
// so this criterion cannot report success before the replacement actually
// happened.
//
// Progress is rendered through the given phaseRenderer, whose finish() this
// function calls exactly once on every exit path. Note that unlike
// scale/stop, this polls rather than consuming a watch stream: the wait is
// generation-aware, and the scaling watch reports counts only, which cannot
// distinguish a replacement from the instance it replaced. The renderer's
// animation ticks independently of this poll, so a 1s poll still animates
// smoothly without polling the server any harder.
func waitForRestartComplete(apiClient *client.Client, serviceName, namespace string, templateGen int64, scale int, timeout time.Duration, renderer *phaseRenderer) error {
	instanceClient := client.NewInstanceClient(apiClient)
	serviceClient := client.NewServiceClient(apiClient)

	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	renderer.start()

	var lastErr error // the last failed poll, nil once one succeeds
	for {
		if time.Now().After(deadline) {
			renderer.finish(false, "timeout")
			return restartTimeoutError(instanceClient, serviceName, namespace, templateGen, timeout, lastErr)
		}

		instances, err := instanceClient.ListInstances(namespace, serviceName, "", "")
		if err != nil {
			// Keep waiting: runed may only be restarting.
			lastErr = err
			<-ticker.C
			continue
		}
		lastErr = nil

		// Surface WHY the update is where it is, and give up promptly on a
		// stall instead of waiting out the full timeout. Without this an
		// operator watched a spinner for ten minutes and then got a generic
		// "timed out" — the reason was in the service record the whole time.
		// Best-effort: a failed lookup just means no narration this tick.
		if svc, serr := serviceClient.GetService(namespace, serviceName); serr == nil && svc != nil {
			next, changed, err := restartScale(svc, scale, namespace)
			if err != nil {
				renderer.finish(false, "stopped")
				return err
			}
			if next != scale {
				scale = next
				renderer.setTarget(scale)
				renderer.note(changed)
			}
			if svc.StatusReason == types.ServiceReasonUpdateStalled {
				renderer.finish(false, "stalled")
				msg := svc.StatusMessage
				if msg == "" {
					msg = "the update stopped making progress"
				}
				return fmt.Errorf("restart stalled: %s — run `rune describe service %s -n %s` "+
					"and `rune get events -n %s` to see which replacement is failing",
					msg, serviceName, namespace, namespace)
			}
			// note() dedups, so a steady hold prints its reason once rather
			// than on every poll.
			if svc.StatusReason == types.ServiceReasonUnknown && svc.StatusMessage != "" {
				renderer.note(svc.StatusMessage)
			} else if svc.Update != nil && svc.Update.Message != "" {
				renderer.note(svc.Update.Message)
			}
		}

		var freshRunning, freshOther, stale int
		var failed []string
		var stuck []string
		for _, inst := range instances {
			// A Failed record kept after a health restart has a replacement
			// of its own; nothing replaces the record.
			if !inst.CountsTowardScale() {
				continue
			}
			gen := int64(0)
			if inst.Metadata != nil {
				gen = inst.Metadata.ServiceGeneration
			}
			if gen >= templateGen {
				if inst.Status == types.InstanceStatusRunning {
					freshRunning++
				} else {
					freshOther++
					if inst.Status == types.InstanceStatusFailed || inst.Status == types.InstanceStatusStalled {
						failed = append(failed, fmt.Sprintf("%s (%s)", inst.Name, inst.Status))
					}
				}
			} else {
				stale++
				// A stale Stalled instance is not progress waiting to happen:
				// it holds the slot and the reconciler will not retry it, so
				// the replacement never gets created. It carries the OLD
				// generation, so the fresh-instance check above never sees it
				// and the wait would print "0/N replaced and ready" until
				// the timeout expired. Surface it and give up promptly. (A
				// stale Failed instance is genuinely mid-retry — leave it.)
				if inst.Status == types.InstanceStatusStalled {
					stuck = append(stuck, fmt.Sprintf("%s (%s)", inst.Name, inst.Status))
				}
			}
		}

		if len(stuck) > 0 {
			renderer.finish(false, "stalled")
			// The restart re-arms stalled instances, but not one whose last
			// create attempt was still running when it looked, nor one
			// whose re-arm failed to save; restarting again re-arms both.
			// A server old enough to lack the re-arm sends Stalled as
			// Pending, so it never gets here.
			return fmt.Errorf("restart cannot proceed: %s used up its create attempts and is stalled, "+
				"so its replacement cannot be created. Check `rune describe service %s -n %s` for the reason "+
				"(an unpullable image or a rejected registry credential is the usual cause), fix it, and run "+
				"`rune restart %s -n %s` again",
				strings.Join(stuck, ", "), serviceName, namespace, serviceName, namespace)
		}

		// "pending" is everything still standing between us and a converged
		// restart: replacements not yet Running, plus old instances that have
		// not drained away.
		renderer.update(utils.ToInt32NonNegative(freshRunning), utils.ToInt32NonNegative(freshOther+stale))
		if len(failed) > 0 {
			renderer.note(fmt.Sprintf("replacement instance(s) unhealthy: %s", strings.Join(failed, ", ")))
		}

		if freshRunning == scale && freshOther == 0 && stale == 0 {
			renderer.finish(true, "")
			return nil
		}

		<-ticker.C
	}
}

// restartScale is how many replacements the wait counts: the service's scale
// now, which a request during the restart may have changed. A stop ends the
// wait, as no replacement will come; changed says what a new scale is.
func restartScale(svc *types.Service, waiting int, namespace string) (scale int, changed string, err error) {
	switch svc.Scale {
	case 0:
		return 0, "", fmt.Errorf("restart of %s ended: the service was stopped while it restarted — "+
			"run `rune restart %s -n %s` to start it", svc.Name, svc.Name, namespace)
	case waiting:
		return waiting, "", nil
	}
	return svc.Scale, fmt.Sprintf("%s was scaled to %d while it restarted; waiting for %d", svc.Name, svc.Scale, svc.Scale), nil
}

// restartTimeoutError says why the wait gave up: why the last check failed,
// or else the instances still in the way.
func restartTimeoutError(instanceClient *client.InstanceClient, serviceName, namespace string, templateGen int64, timeout time.Duration, lastErr error) error {
	hint := fmt.Sprintf("run `rune get instances -n %s` or `rune describe service %s -n %s` to investigate", namespace, serviceName, namespace)
	if lastErr != nil {
		return fmt.Errorf("timed out after %s waiting for restart to complete; the last check failed: %v — %s", timeout, lastErr, hint)
	}
	if problems := restartProblems(instanceClient, serviceName, namespace, templateGen); problems != "" {
		return fmt.Errorf("timed out after %s waiting for restart to complete; problem instances: %s — %s", timeout, problems, hint)
	}
	return fmt.Errorf("timed out after %s waiting for restart to complete — %s", timeout, hint)
}

// restartProblems summarizes non-Running replacement instances for the
// timeout error message. A slot waiting out a restart pause has no instance,
// only the record kept after its last failure, so the newest of those of the
// restarted version say how it ended.
func restartProblems(instanceClient *client.InstanceClient, serviceName, namespace string, templateGen int64) string {
	instances, err := instanceClient.ListInstances(namespace, serviceName, "", "")
	if err != nil {
		return ""
	}
	var problems []string
	named := map[string]bool{}
	var kept []*types.Instance
	for _, inst := range instances {
		if inst.Metadata == nil || inst.Metadata.ServiceGeneration < templateGen {
			continue
		}
		switch {
		case inst.Status == types.InstanceStatusRunning:
			named[inst.Name] = true // its slot is fine, whatever failed before
		case inst.CountsTowardScale():
			problems = append(problems, fmt.Sprintf("%s (%s)", inst.Name, inst.Status))
			named[inst.Name] = true
		case inst.Status == types.InstanceStatusFailed:
			kept = append(kept, inst)
		}
	}
	slices.SortFunc(kept, func(a, b *types.Instance) int {
		if c := b.FailedAt.Compare(*a.FailedAt); c != 0 {
			return c
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	for _, inst := range kept {
		if named[inst.Name] {
			continue
		}
		named[inst.Name] = true
		if inst.StatusMessage == "" {
			problems = append(problems, fmt.Sprintf("%s (%s)", inst.Name, inst.Status))
		} else {
			problems = append(problems, fmt.Sprintf("%s (%s: %s)", inst.Name, inst.Status, printable(inst.StatusMessage)))
		}
	}
	if len(problems) > maxRestartProblems {
		problems = append(problems[:maxRestartProblems], fmt.Sprintf("%d more", len(problems)-maxRestartProblems))
	}
	return strings.Join(problems, ", ")
}

// maxRestartProblems bounds the timeout message, as the server bounds the
// problems it reports to `rune scale`.
const maxRestartProblems = 3
