package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/cobra"
)

// deleteOptions holds the options for the delete command
type deleteOptions struct {
	cmdOptions

	force          bool
	timeoutSeconds int32
	detach         bool
	dryRun         bool
	gracePeriod    int32
	now            bool
	ignoreNotFound bool
	finalizers     []string
	output         string
	noDependencies bool

	abandonFinalizers bool
}

// newDeleteCmd creates the delete command
func newDeleteCmd() *cobra.Command {
	opts := &deleteOptions{}
	cmd := &cobra.Command{
		Use:     "delete",
		Aliases: []string{"remove", "rm"},
		Short:   "Delete targets and manage deletion operations",
		Long: `Delete targets and manage deletion operations.

This command provides a safe and controlled way to remove targets (services,
secrets, configmaps, volumes, storage classes) from the Rune platform and
manage ongoing deletion operations.

Available subcommands:
  delete service       <name>    - Delete a service and its resources
  delete secret        <name>    - Delete a secret
  delete config        <name>    - Delete a configmap
  delete volume        <name>    - Delete a volume
  delete storageclass  <name>    - Delete a (cluster-scoped) storage class
  delete list                    - List deletion operations
  delete status <deletion-id>    - Get status of a deletion operation

Shorthand usage:
  delete <name>                  - Resolves <name> against service, then
                                   secret, configmap, volume, storage class
                                   in that order. Use the explicit subcommand
                                   when the name might collide across types.

Examples:
  # Delete a service using shorthand
  rune delete my-service

  # Delete a service using full command
  rune delete service my-service

  # Delete a secret explicitly (recommended when same name might exist as a service)
  rune delete secret my-credentials -n shared

  # Delete a service with flags
  rune delete my-service --force --output json

  # List all deletion operations
  rune delete list

  # List deletion operations in a specific namespace
  rune delete list --namespace production

  # Get status of a specific deletion
  rune delete status abc123-def456`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runDelete(cmd, args, opts)
		},
	}

	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "default", "Namespace of the target")
	cmd.Flags().BoolVarP(&opts.force, "force", "f", false, "Skip confirmation prompt")
	cmd.Flags().Int32VarP(&opts.timeoutSeconds, "timeout", "t", 30, "Graceful shutdown timeout in seconds")
	cmd.Flags().BoolVar(&opts.detach, "detach", false, "Start deletion and return immediately")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show what would be deleted without actually deleting")
	cmd.Flags().Int32Var(&opts.gracePeriod, "grace-period", 0, "Grace period for graceful shutdown (alternative to --timeout)")
	cmd.Flags().BoolVar(&opts.now, "now", false, "Immediate deletion without graceful shutdown")
	cmd.Flags().BoolVar(&opts.ignoreNotFound, "ignore-not-found", false, "Don't error if target doesn't exist")
	cmd.Flags().StringSliceVar(&opts.finalizers, "finalizers", nil, "Optional finalizers to run")
	cmd.Flags().StringVarP(&opts.output, "output", "o", "text", "Output format (text, json, yaml)")
	cmd.Flags().BoolVar(&opts.noDependencies, "no-dependencies", false, "Ignore dependents and proceed with deletion")

	// Mark mutually exclusive flags
	cmd.MarkFlagsMutuallyExclusive("detach", "now")
	cmd.MarkFlagsMutuallyExclusive("timeout", "grace-period")

	// Add subcommands
	cmd.AddCommand(newDeleteServiceCmd())
	cmd.AddCommand(newDeleteSecretSubCmd())
	cmd.AddCommand(newDeleteConfigSubCmd())
	cmd.AddCommand(newDeleteVolumeSubCmd())
	cmd.AddCommand(newDeleteStorageClassSubCmd())
	cmd.AddCommand(newDeleteListCmd())
	cmd.AddCommand(newDeleteStatusCmd())

	return cmd
}

// newDeleteSecretSubCmd lets operators write `rune delete secret <name>`
// symmetric with `rune create secret <name>`. Delegates to the same
// handler the umbrella shorthand uses (and that `rune secret delete`
// has historically called).
func newDeleteSecretSubCmd() *cobra.Command {
	opts := &deleteOptions{}
	cmd := &cobra.Command{
		Use:           "secret <name>",
		Short:         "Delete a secret",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runDeleteSecret(cmd.Context(), args[0], opts)
		},
	}
	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "default", "Namespace of the secret")
	cmd.Flags().BoolVar(&opts.ignoreNotFound, "ignore-not-found", false, "Don't error if the secret doesn't exist")
	cmd.Flags().BoolVarP(&opts.force, "yes", "y", false, "Delete without confirmation, even if the secret can't be read with the current master key")
	return cmd
}

// newDeleteConfigSubCmd: `rune delete config <name>`. Mirrors
// newDeleteSecretSubCmd for configmaps.
func newDeleteConfigSubCmd() *cobra.Command {
	opts := &deleteOptions{}
	cmd := &cobra.Command{
		Use:           "config <name>",
		Aliases:       []string{"configmap"},
		Short:         "Delete a configmap",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runDeleteConfigmap(cmd.Context(), args[0], opts)
		},
	}
	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "default", "Namespace of the configmap")
	cmd.Flags().BoolVar(&opts.ignoreNotFound, "ignore-not-found", false, "Don't error if the configmap doesn't exist")
	return cmd
}

// newDeleteVolumeSubCmd: `rune delete volume <name>`. Mirrors
// newDeleteSecretSubCmd for namespaced volumes.
func newDeleteVolumeSubCmd() *cobra.Command {
	opts := &deleteOptions{}
	var volume volumeDeleteOptions
	cmd := &cobra.Command{
		Use:           "volume <name>",
		Short:         "Delete a volume",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runDeleteVolume(args[0], opts, volume)
		},
	}
	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "default", "Namespace of the volume")
	volume.addFlags(cmd)
	cmd.Flags().BoolVar(&opts.ignoreNotFound, "ignore-not-found", false, "Don't error if the volume doesn't exist")
	return cmd
}

// newDeleteStorageClassSubCmd: `rune delete storageclass <name>`.
// Cluster-scoped — no namespace flag.
func newDeleteStorageClassSubCmd() *cobra.Command {
	opts := &deleteOptions{}
	cmd := &cobra.Command{
		Use:           "storageclass <name>",
		Aliases:       []string{"sc"},
		Short:         "Delete a (cluster-scoped) storage class",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDeleteStorageClass(cmd.Context(), args[0], opts)
		},
	}
	cmd.Flags().BoolVar(&opts.ignoreNotFound, "ignore-not-found", false, "Don't error if the storage class doesn't exist")
	return cmd
}

func runDelete(cmd *cobra.Command, args []string, opts *deleteOptions) error {
	if len(args) > 0 {
		return deleteShorthand(cmd.Context(), args[0], opts, shorthandKinds)
	}
	return cmd.Help()
}

// deleteKind deletes target as one kind of resource.
type deleteKind func(ctx context.Context, target string, opts *deleteOptions) error

// shorthandKinds are the kinds `rune delete <name>` tries, in order. The
// first must be service: it is the only one with a dry run.
var shorthandKinds = []deleteKind{
	runServiceDelete,
	runDeleteSecret,
	runDeleteConfigmap,
	// Never forced: a volume in use is refused, not deleted.
	func(_ context.Context, target string, opts *deleteOptions) error {
		return runDeleteVolume(target, opts, volumeDeleteOptions{})
	},
	runDeleteStorageClass,
}

// deleteShorthand deletes target as the first of kinds that has it.
func deleteShorthand(ctx context.Context, target string, opts *deleteOptions, kinds []deleteKind) error {
	each := *opts
	each.ignoreNotFound = false
	// Only a service delete has a dry run; the other kinds would really
	// be deleted.
	if opts.dryRun {
		err := kinds[0](ctx, target, &each)
		if !errors.Is(err, client.ErrNotFound) {
			return err
		}
		if opts.ignoreNotFound {
			fmt.Printf("%s/%s is not a service; --dry-run covers services only (ignored)\n", opts.namespace, target)
			return nil
		}
		return fmt.Errorf("--dry-run covers services only, and %s/%s is not a service: %w", opts.namespace, target, err)
	}
	// Each kind is tried with --ignore-not-found off, so a missing service
	// moves on to the next kind instead of ending the search. Only the
	// server's NotFound moves on: any other failure, such as a read that
	// merely says "not found", is reported, so it never deletes another
	// kind by this name.
	for _, kind := range kinds {
		if err := kind(ctx, target, &each); !errors.Is(err, client.ErrNotFound) {
			return err
		}
	}
	if opts.ignoreNotFound {
		fmt.Printf("%s not found in namespace %s (ignored)\n", target, opts.namespace)
		return nil
	}
	return fmt.Errorf("failed to delete resource '%s' in namespace %s: %w", target, opts.namespace, client.ErrNotFound)
}

// newDeleteServiceCmd creates the service deletion subcommand
func newDeleteServiceCmd() *cobra.Command {
	opts := &deleteOptions{}

	cmd := &cobra.Command{
		Use:   "service <service-name>",
		Short: "Delete a service and its resources",
		Long: `Delete a service and all its associated resources.

This command provides a safe and controlled way to remove services from the Rune platform.
It ensures proper cleanup of all associated resources while maintaining data integrity.

The deletion process includes:
1. Graceful shutdown of running instances
2. Cleanup of associated resources (volumes, networks, etc.)
3. Deregistration from service discovery
4. Removal from the service registry

By default, the command shows real-time progress and waits for completion.
Use --detach to start deletion in the background and return immediately.

Examples:
  # Delete a service with confirmation (shows real-time progress)
  rune delete service my-service

  # Delete a service without confirmation
  rune delete service my-service --force

  # Delete a service and return immediately (background deletion)
  rune delete service my-service --detach

  # Show what would be deleted without actually deleting
  rune delete service my-service --dry-run

  # Delete a service immediately without graceful shutdown
  rune delete service my-service --now

  # Delete a service with custom grace period
  rune delete service my-service --grace-period 60

  # Delete a service and ignore if it doesn't exist
  rune delete service my-service --ignore-not-found`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runServiceDelete(cmd.Context(), args[0], opts)
		},
	}

	// Add flags
	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "default", "Namespace of the service")
	cmd.Flags().BoolVarP(&opts.force, "force", "f", false, "Skip confirmation prompt")
	cmd.Flags().BoolVar(&opts.abandonFinalizers, "abandon-finalizers", false,
		"For a service already being deleted: skip its remaining cleanup and remove the record. "+
			"Anything that cleanup would have removed (e.g. owned volumes) is left for you")
	cmd.Flags().Int32VarP(&opts.timeoutSeconds, "timeout", "t", 30, "Graceful shutdown timeout in seconds")
	cmd.Flags().BoolVar(&opts.detach, "detach", false, "Start deletion and return immediately")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show what would be deleted without actually deleting")
	cmd.Flags().Int32Var(&opts.gracePeriod, "grace-period", 0, "Grace period for graceful shutdown (alternative to --timeout)")
	cmd.Flags().BoolVar(&opts.now, "now", false, "Immediate deletion without graceful shutdown")
	cmd.Flags().BoolVar(&opts.ignoreNotFound, "ignore-not-found", false, "Don't error if service doesn't exist")
	cmd.Flags().StringSliceVar(&opts.finalizers, "finalizers", nil, "Optional finalizers to run")
	cmd.Flags().StringVarP(&opts.output, "output", "o", "text", "Output format (text, json, yaml)")
	cmd.Flags().BoolVar(&opts.noDependencies, "no-dependencies", false, "Ignore dependents and proceed with deletion")

	// Mark mutually exclusive flags
	cmd.MarkFlagsMutuallyExclusive("detach", "now")
	cmd.MarkFlagsMutuallyExclusive("timeout", "grace-period")

	return cmd
}

// listOptions holds the options for the list subcommand
type listOptions struct {
	cmdOptions

	namespace string
	status    string
	output    string
}

// newDeleteListCmd creates the list subcommand
func newDeleteListCmd() *cobra.Command {
	opts := &listOptions{}

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List deletion operations",
		Long: `List deletion operations with optional filtering.

This command shows all deletion operations, both active and completed.
You can filter by namespace and status to narrow down the results.

Examples:
  # List all deletion operations
  rune delete list

  # List deletion operations in a specific namespace
  rune delete list --namespace production

  # List only active deletion operations
  rune delete list --status in_progress

  # List failed deletion operations
  rune delete list --status failed

  # Output as JSON
  rune delete list --output json`,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runDeleteList(cmd.Context(), opts)
		},
	}

	// Add flags
	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "", "Filter by namespace (empty for all namespaces)")
	cmd.Flags().StringVarP(&opts.status, "status", "s", "", "Filter by status (in_progress, completed, failed, cancelled)")
	cmd.PersistentFlags().StringVarP(&opts.output, "output", "o", "text", "Output format (text, json, yaml)")

	return cmd
}

// deleteStatusOptions holds the options for the status subcommand
type deleteStatusOptions struct {
	namespace string
	output    string
}

// newDeleteStatusCmd creates the status subcommand
func newDeleteStatusCmd() *cobra.Command {
	opts := &deleteStatusOptions{}

	cmd := &cobra.Command{
		Use:   "status <deletion-id>",
		Short: "Get status of a deletion operation",
		Long: `Get detailed status of a specific deletion operation.

This command shows the current status, progress, and details of a deletion operation.
Use the deletion ID returned from 'rune delete service --detach' or 'rune delete list'.

Examples:
  # Get status of a deletion operation
  rune delete status abc123-def456

  # Get status as JSON
  rune delete status abc123-def456 --output json`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runDeleteStatus(cmd.Context(), args[0], opts)
		},
	}

	// Add flags
	cmd.PersistentFlags().StringVarP(&opts.output, "output", "o", "text", "Output format (text, json, yaml)")
	cmd.PersistentFlags().StringVarP(&opts.namespace, "namespace", "n", "", "Namespace of the target")

	return cmd
}

// runServiceDelete executes the delete command
func runServiceDelete(ctx context.Context, serviceName string, opts *deleteOptions) error {
	// Validate flags
	if err := validateDeleteFlags(opts); err != nil {
		return err
	}

	// Create API client
	apiClient, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return fmt.Errorf("failed to create API client: %w", err)
	}
	defer apiClient.Close()

	// Create service client
	serviceClient := client.NewServiceClient(apiClient)

	// Use grace period if specified
	if opts.gracePeriod > 0 {
		opts.timeoutSeconds = opts.gracePeriod
	}

	// Handle dry run
	if opts.dryRun {
		return handleDryRun(ctx, serviceClient, serviceName, opts)
	}

	// Handle confirmation unless force is specified
	if !opts.force && !opts.dryRun {
		confirm := confirmDeletion
		if opts.abandonFinalizers {
			confirm = confirmAbandonFinalizers
		}
		if err := confirm(ctx, serviceClient, serviceName, opts.namespace); err != nil {
			if opts.ignores(err) {
				fmt.Printf("Service %s/%s not found (ignored)\n", opts.namespace, serviceName)
				return nil
			}
			return err
		}
	}

	// Create the deletion request
	deleteReq := &generated.DeleteServiceRequest{
		Name:      serviceName,
		Namespace: opts.namespace,
		Force:     opts.force || opts.noDependencies,

		AbandonFinalizers: opts.abandonFinalizers,
		TimeoutSeconds:    opts.timeoutSeconds,
		Detach:            opts.detach,
		DryRun:            opts.dryRun,
		GracePeriod:       opts.gracePeriod,
		Now:               opts.now,
		IgnoreNotFound:    opts.ignoreNotFound,
		Finalizers:        opts.finalizers,
	}

	// Execute deletion
	resp, err := serviceClient.DeleteServiceWithRequest(deleteReq)
	if err != nil {
		if opts.ignores(err) {
			fmt.Printf("Service %s/%s not found (ignored)\n", opts.namespace, serviceName)
			return nil
		}
		return fmt.Errorf("failed to delete service: %w", err)
	}

	// Convert response to expected format
	deletionResp := &types.DeletionResponse{
		DeletionID: resp.DeletionId,
		Status:     resp.Status.Message,
		Warnings:   resp.Warnings,
		Errors:     resp.Errors,
	}

	// Handle response based on output format
	switch opts.output {
	case "json":
		return outputJSON(deletionResp)
	case "yaml":
		return outputYAML(deletionResp)
	default:
		return handleTextOutput(ctx, serviceClient, deletionResp, opts)
	}
}

// validateDeleteFlags validates the delete command flags
func validateDeleteFlags(opts *deleteOptions) error {
	if opts.timeoutSeconds < 0 {
		return fmt.Errorf("timeout must be non-negative")
	}

	if opts.gracePeriod < 0 {
		return fmt.Errorf("grace-period must be non-negative")
	}

	if opts.now && (opts.timeoutSeconds > 0 || opts.gracePeriod > 0) {
		return fmt.Errorf("--now cannot be used with --timeout or --grace-period")
	}

	validOutputs := []string{"text", "json", "yaml"}
	valid := false
	for _, v := range validOutputs {
		if opts.output == v {
			valid = true
			break
		}
	}
	if !valid {
		return fmt.Errorf("invalid output format: %s (valid: %s)", opts.output, strings.Join(validOutputs, ", "))
	}

	return nil
}

// confirmDeletion prompts the user for confirmation
func confirmDeletion(ctx context.Context, serviceClient *client.ServiceClient, serviceName, namespace string) error {
	// Get service details for confirmation
	service, err := serviceClient.GetService(namespace, serviceName)
	if err != nil {
		return fmt.Errorf("failed to get service details: %w", err)
	}

	// Display service information
	fmt.Printf("Service: %s/%s\n", service.Namespace, service.Name)
	fmt.Printf("Image: %s\n", service.Image)
	if service.ImagePull != "" {
		fmt.Printf("ImagePull: %s\n", service.ImagePull)
	}
	fmt.Printf("Scale: %d\n", service.Scale)
	fmt.Printf("Status: %s\n", service.Status)

	yes, err := askYesNo(os.Stdin, isInteractive(), "Are you sure you want to delete this service? (y/N): ")
	if err == nil && !yes {
		fmt.Println("Deletion cancelled.")
		os.Exit(0)
	}
	return err
}

// askYesNo asks a question before a delete. No answer is an error, not a no: a
// script would otherwise take it for a delete that worked. Other text is no
// answer either: it may be the next line of a script that bash reads from the
// same input. Only at a terminal does an empty line mean no.
func askYesNo(in io.Reader, terminal bool, question string) (bool, error) {
	fmt.Print(question)
	line, err := readLine(in)
	switch answer := strings.ToLower(strings.TrimSpace(line)); {
	case answer == "y" || answer == "yes":
		return true, nil
	case answer == "n" || answer == "no", terminal && err == nil && answer == "":
		return false, nil
	}
	fmt.Println()
	return false, errors.New("nothing was deleted, because the question wasn't answered with y or n. Pipe in y to confirm, " +
		"or pass --force, which also skips the check for services that depend on this one")
}

// confirmAbandonFinalizers asks before skipping a stuck teardown's remaining
// cleanup, which cannot be undone.
func confirmAbandonFinalizers(_ context.Context, serviceClient *client.ServiceClient, serviceName, namespace string) error {
	if _, err := serviceClient.GetService(namespace, serviceName); err != nil {
		return fmt.Errorf("failed to get service details: %w", err)
	}
	fmt.Printf("Service %s/%s will be removed without finishing its cleanup.\n", namespace, serviceName)
	fmt.Println("Anything that cleanup would have removed (e.g. owned volumes) is left for you.")
	yes, err := askYesNo(os.Stdin, isInteractive(), "Abandon the remaining cleanup? (y/N): ")
	if err == nil && !yes {
		fmt.Println("Cancelled.")
		os.Exit(0)
	}
	return err
}

// handleDryRun handles dry run mode
func handleDryRun(ctx context.Context, serviceClient *client.ServiceClient, serviceName string, opts *deleteOptions) error {
	// Create the deletion request with dry run enabled
	deleteReq := &generated.DeleteServiceRequest{
		Name:           serviceName,
		Namespace:      opts.namespace,
		Force:          opts.force,
		TimeoutSeconds: opts.timeoutSeconds,
		Detach:         opts.detach,
		DryRun:         true, // Always true for dry run
		GracePeriod:    opts.gracePeriod,
		Now:            opts.now,
		IgnoreNotFound: opts.ignoreNotFound,
		Finalizers:     opts.finalizers,

		AbandonFinalizers: opts.abandonFinalizers,
	}

	// Execute dry run deletion
	resp, err := serviceClient.DeleteServiceWithRequest(deleteReq)
	if err != nil {
		if opts.ignores(err) {
			notFoundResp := map[string]string{
				"status":  "not_found",
				"message": fmt.Sprintf("Service %s/%s not found (would be ignored)", opts.namespace, serviceName),
			}

			// Handle output based on format
			switch opts.output {
			case "json":
				return outputJSON(notFoundResp)
			case "yaml":
				return outputYAML(notFoundResp)
			default:
				fmt.Printf("Service %s/%s not found (would be ignored)\n", opts.namespace, serviceName)
				return nil
			}
		}
		return fmt.Errorf("failed to perform dry run: %w", err)
	}

	// Convert response to expected format (same as runDelete)
	dryRunResp := &types.DeletionResponse{
		DeletionID: resp.DeletionId,
		Status:     resp.Status.Message,
		Warnings:   resp.Warnings,
		Errors:     resp.Errors,
		Finalizers: convertProtoFinalizersToTypes(resp.Finalizers),
	}

	// Handle response based on output format (same pattern as runDelete)
	switch opts.output {
	case "json":
		return outputJSON(dryRunResp)
	case "yaml":
		return outputYAML(dryRunResp)
	default:
		return handleDryRunTextOutput(dryRunResp, opts.namespace, serviceName, opts.abandonFinalizers)
	}
}

// handleDryRunTextOutput handles text output for dry run operations
func handleDryRunTextOutput(dryRunResp *types.DeletionResponse, namespace, serviceName string, abandon bool) error {
	// Text output
	if abandon {
		fmt.Printf("Dry run: would abandon the remaining cleanup of service %s/%s\n", namespace, serviceName)
	} else {
		fmt.Printf("Dry run: Service %s/%s would be deleted\n", namespace, serviceName)
	}

	// Show what would be deleted
	if len(dryRunResp.Finalizers) > 0 {
		fmt.Println("\nCleanup operations that would be performed:")
		for i, finalizer := range dryRunResp.Finalizers {
			fmt.Printf("  %d. %s\n", i+1, finalizer.Type)
		}
	}

	// Show warnings if any
	if len(dryRunResp.Warnings) > 0 {
		fmt.Println("\nWarnings:")
		for _, warning := range dryRunResp.Warnings {
			fmt.Printf("  - %s\n", warning)
		}
	}

	// Show errors if any
	if len(dryRunResp.Errors) > 0 {
		fmt.Println("\nErrors:")
		for _, err := range dryRunResp.Errors {
			fmt.Printf("  - %s\n", err)
		}
	}

	return nil
}

// handleTextOutput handles text output format
func handleTextOutput(ctx context.Context, serviceClient *client.ServiceClient, resp *types.DeletionResponse, opts *deleteOptions) error {
	fmt.Printf("Deletion initiated for service\n")
	fmt.Printf("Status: %s\n", resp.Status)

	// Display warnings if any
	if len(resp.Warnings) > 0 {
		fmt.Println("\nWarnings:")
		for _, warning := range resp.Warnings {
			fmt.Printf("  - %s\n", warning)
		}
	}

	// Display errors if any
	if len(resp.Errors) > 0 {
		fmt.Println("\nErrors:")
		for _, err := range resp.Errors {
			fmt.Printf("  - %s\n", err)
		}
	}

	// Display cleanup operations
	if len(resp.Finalizers) > 0 {
		fmt.Println("\nCleanup operations:")
		for i, finalizer := range resp.Finalizers {
			fmt.Printf("  %d. %s\n", i+1, finalizer.Type)
		}
	}

	// Abandoning finalizers has no deletion operation of its own to follow:
	// the record is removed on the next reconcile.
	if opts.abandonFinalizers {
		fmt.Println("\nRemaining cleanup abandoned; the service record will be removed shortly.")
		return nil
	}

	// If detach mode, just return
	if opts.detach {
		fmt.Printf("\nDeletion started in background. Use 'rune get deletion %s' to check progress.\n", resp.DeletionID)
		return nil
	}

	// Default behavior: monitor progress in real-time
	err := monitorDeletion(ctx, serviceClient, opts.namespace, resp.DeletionID)
	if errors.Is(err, client.ErrPermissionDenied) {
		return acceptedNotFollowed("deletion", err)
	}
	return err
}

// monitorDeletion monitors the deletion progress using service watcher
func monitorDeletion(ctx context.Context, serviceClient *client.ServiceClient, namespace, deletionID string) error {
	fmt.Println("\nMonitoring deletion progress...")

	// Get initial deletion status
	statusResp, err := serviceClient.GetDeletionStatus(namespace, deletionID)
	if err != nil {
		return fmt.Errorf("failed to get initial deletion status: %w", err)
	}

	if statusResp.Operation == nil {
		return fmt.Errorf("no operation found for deletion ID %s", deletionID)
	}

	serviceName := statusResp.Operation.ServiceName

	// Debug: Check if serviceName and namespace are populated
	if serviceName == "" {
		return fmt.Errorf("service name is empty in deletion operation")
	}
	if namespace == "" {
		return fmt.Errorf("namespace is empty in deletion operation")
	}

	// Check if deletion is already complete
	if statusResp.Operation.Status == "completed" {
		fmt.Println("✓ Deletion completed successfully")
		return nil
	}

	fmt.Printf("Watching service %s/%s for deletion...\n", namespace, serviceName)

	// Try to get the service to see if it still exists
	service, err := serviceClient.GetService(namespace, serviceName)
	if err != nil {
		// Service not found - deletion already completed
		if errors.Is(err, client.ErrNotFound) {
			fmt.Println("✓ Service already deleted")
			return nil
		}
		return fmt.Errorf("failed to check service status: %w", err)
	}

	fmt.Printf("Service still exists (Status: %s), starting watch...\n", service.Status)

	// Start watching the service for changes
	fieldSelector := fmt.Sprintf("name=%s", serviceName)
	eventCh, cancelWatch, err := serviceClient.WatchServices(namespace, "", fieldSelector)
	if err != nil {
		return fmt.Errorf("failed to watch service: %w", err)
	}
	defer func() {
		cancelWatch()
		// WatchServices may already be sending when the status check wins.
		for range eventCh {
		}
	}()

	// WatchServices returns before the server subscribes. A service deleted
	// after GetService but before the initial snapshot produces no event.
	// Check the operation while the watch is silent, then rely on events.
	recheck := time.NewTimer(time.Second)
	defer recheck.Stop()
	var result <-chan bool
	completed := func() bool {
		status, err := serviceClient.GetDeletionStatus(namespace, deletionID)
		return err == nil && status.GetOperation().GetStatus() == "completed"
	}
	timeout := time.After(30 * time.Second)

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-recheck.C:
			// A slow status call must not block cancellation or watch events.
			// Buffer its answer in case the watch takes over in the meantime.
			answer := make(chan bool, 1)
			result = answer
			go func() { answer <- completed() }()

		case done := <-result:
			if done {
				fmt.Println("✓ Deletion completed successfully")
				return nil
			}
			result = nil
			recheck.Reset(time.Second)

		case <-timeout:
			if result == nil && completed() {
				fmt.Println("✓ Deletion completed successfully")
				return nil
			}
			fmt.Println("⚠ Deletion monitoring timed out after 30 seconds")
			return nil

		case event, ok := <-eventCh:
			recheck.Stop()
			result = nil
			if !ok {
				// Channel closed, service watch ended - this likely means the service was deleted
				fmt.Println("✓ Deletion completed successfully")
				return nil
			}

			if event.Error != nil {
				return fmt.Errorf("watch error: %w", event.Error)
			}

			switch event.EventType {
			case "MODIFIED":
				// Service is being modified (probably status updates during deletion)
				fmt.Printf("Service status: %s\n", event.Service.Status)
			case "DELETED":
				fmt.Println("✓ Service deleted successfully")
				return nil
			}
		}
	}
}

// convertProtoFinalizersToTypes converts protobuf finalizers to types finalizers
func convertProtoFinalizersToTypes(protoFinalizers []*generated.Finalizer) []types.Finalizer {
	result := make([]types.Finalizer, len(protoFinalizers))
	for i, protoFinalizer := range protoFinalizers {
		finalizer := types.Finalizer{
			ID:     protoFinalizer.Id,
			Type:   types.FinalizerType(protoFinalizer.Type),
			Status: types.FinalizerStatus(protoFinalizer.Status),
			Error:  protoFinalizer.Error,
		}

		// Convert timestamps
		finalizer.CreatedAt = time.Unix(protoFinalizer.CreatedAt, 0)
		finalizer.UpdatedAt = time.Unix(protoFinalizer.UpdatedAt, 0)
		if protoFinalizer.CompletedAt > 0 {
			completedAt := time.Unix(protoFinalizer.CompletedAt, 0)
			finalizer.CompletedAt = &completedAt
		}

		// Convert dependencies
		if len(protoFinalizer.Dependencies) > 0 {
			finalizer.Dependencies = make([]types.FinalizerDependency, len(protoFinalizer.Dependencies))
			for j, protoDep := range protoFinalizer.Dependencies {
				finalizer.Dependencies[j] = types.FinalizerDependency{
					DependsOn: types.FinalizerType(protoDep.DependsOn),
					Required:  protoDep.Required,
				}
			}
		}

		result[i] = finalizer
	}
	return result
}

// runDeleteList executes the list subcommand
func runDeleteList(ctx context.Context, opts *listOptions) error {
	// Create API client
	apiClient, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return fmt.Errorf("failed to create API client: %w", err)
	}
	defer apiClient.Close()

	// Create service client
	serviceClient := client.NewServiceClient(apiClient)

	// Create the list request
	listReq := &generated.ListDeletionOperationsRequest{
		Namespace: opts.namespace,
		Status:    opts.status,
	}

	// Execute list
	resp, err := serviceClient.ListDeletionOperations(listReq.Namespace, listReq.Status)
	if err != nil {
		return fmt.Errorf("failed to list deletion operations: %w", err)
	}

	// Handle response based on output format
	switch opts.output {
	case "json":
		return outputJSON(resp.Operations)
	case "yaml":
		return outputYAML(resp.Operations)
	default:
		return outputDeleteTable(resp.Operations, opts)
	}
}

// runDeleteStatus executes the status subcommand
func runDeleteStatus(ctx context.Context, deletionID string, opts *deleteStatusOptions) error {
	// Create API client
	apiClient, err := newAPIClient("", "")
	if err != nil {
		return fmt.Errorf("failed to create API client: %w", err)
	}
	defer apiClient.Close()

	// Create service client
	serviceClient := client.NewServiceClient(apiClient)

	// Create the status request
	statusReq := &generated.GetDeletionStatusRequest{
		Namespace: opts.namespace,
		Name:      deletionID,
	}

	// Execute status
	resp, err := serviceClient.GetDeletionStatus(statusReq.Namespace, statusReq.Name)
	if err != nil {
		return fmt.Errorf("failed to get deletion status: %w", err)
	}

	// Handle response based on output format
	switch opts.output {
	case "json":
		return outputJSON(resp.Operation)
	case "yaml":
		return outputYAML(resp.Operation)
	default:
		return outputDeleteStatusText(resp.Operation)
	}
}

// outputDeleteStatusText outputs deletion status in text format
func outputDeleteStatusText(operation *generated.DeletionOperation) error {
	fmt.Printf("Deletion ID: %s\n", operation.Id)
	fmt.Printf("Namespace: %s\n", operation.Namespace)
	fmt.Printf("Service: %s\n", operation.ServiceName)
	fmt.Printf("Status: %s\n", operation.Status)
	fmt.Printf("Start Time: %s\n", time.Unix(operation.StartTime, 0).Format(time.RFC3339))

	if operation.EndTime > 0 {
		fmt.Printf("End Time: %s\n", time.Unix(operation.EndTime, 0).Format(time.RFC3339))
		duration := time.Unix(operation.EndTime, 0).Sub(time.Unix(operation.StartTime, 0))
		fmt.Printf("Duration: %s\n", duration.String())
	}

	fmt.Printf("Progress: %d/%d instances\n", operation.DeletedInstances, operation.TotalInstances)

	if operation.FailedInstances > 0 {
		fmt.Printf("Failed: %d instances\n", operation.FailedInstances)
	}

	if operation.FailureReason != "" {
		fmt.Printf("Failure Reason: %s\n", operation.FailureReason)
	}

	if len(operation.PendingOperations) > 0 {
		fmt.Printf("Pending Operations:\n")
		for _, op := range operation.PendingOperations {
			fmt.Printf("  - %s\n", op)
		}
	}

	if len(operation.Finalizers) > 0 {
		fmt.Printf("Finalizers:\n")
		for _, finalizer := range operation.Finalizers {
			fmt.Printf("  - %s: %s\n", finalizer.Type, finalizer.Status)
			if finalizer.Error != "" {
				fmt.Printf("    Error: %s\n", finalizer.Error)
			}
		}
	}

	return nil
}

func init() { rootCmd.AddCommand(newDeleteCmd()) }

// runDeleteSecret deletes a secret by name using the SecretClient
func runDeleteSecret(ctx context.Context, name string, opts *deleteOptions) error {
	apiClient, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return err
	}
	defer apiClient.Close()
	sc := client.NewSecretClient(apiClient)

	// A secret the current master key can't read can still be deleted — delete
	// needs no key — but the delete is permanent, so confirm first unless --yes.
	if !opts.force {
		if _, gerr := sc.GetSecret(opts.namespace, name); gerr != nil && isUnreadableSecretErr(gerr) {
			fmt.Printf("Secret %s/%s cannot be read with the current master key.\n", opts.namespace, name)
			if isStoreLockedErr(gerr) {
				// The whole store is locked (no usable key), so "start fresh" advice fits.
				fmt.Println("Deleting it is permanent. If the key is lost for good, deleting every secret lets runed start fresh on restart: it makes a new key for a file-based source; an env key (RUNE_MASTER_KEY) must be set.")
			} else {
				// The server is healthy; only this record was written under a
				// different key. Deleting every secret is not the remedy.
				fmt.Println("It was written under a different master key. Deleting it is permanent and cannot be undone.")
			}
			ok, aerr := askYesNoSecret(os.Stdin, isInteractive(), "Delete it anyway? (y/N): ")
			if aerr != nil {
				return aerr
			}
			if !ok {
				fmt.Println("Nothing was deleted.")
				return nil
			}
		}
	}

	if err := sc.DeleteSecret(opts.namespace, name); err != nil {
		if opts.ignores(err) {
			fmt.Printf("Secret %s/%s not found (ignored)\n", opts.namespace, name)
			return nil
		}
		return err
	}
	fmt.Printf("Secret %s/%s deleted\n", opts.namespace, name)
	return nil
}

// isUnreadableSecretErr reports a server error that means the secret exists but
// the current master key cannot read it (missing or wrong key). The message is
// the stable signal; the gRPC code (FailedPrecondition) is shared with other
// preconditions, so we match on the master-key wording the server uses.
func isUnreadableSecretErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "master key")
}

// isStoreLockedErr distinguishes a store-wide lock (no usable key at all — the
// startup gate refused it) from a single record written under a different key
// on an otherwise-healthy server. The server phrases the single-record case as
// "the secret exists but cannot be decrypted"; every other master-key message
// is store-level. Only the store-wide case warrants "start fresh" advice.
func isStoreLockedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "master key") && !strings.Contains(msg, "the secret exists but cannot be decrypted")
}

// askYesNoSecret is askYesNo with a hint that fits `rune delete secret`, which
// has --yes (not --force) to skip the prompt.
func askYesNoSecret(in io.Reader, terminal bool, question string) (bool, error) {
	fmt.Print(question)
	line, err := readLine(in)
	switch answer := strings.ToLower(strings.TrimSpace(line)); {
	case answer == "y" || answer == "yes":
		return true, nil
	case answer == "n" || answer == "no", terminal && err == nil && answer == "":
		return false, nil
	}
	fmt.Println()
	return false, errors.New("nothing was deleted, because the question wasn't answered with y or n; pipe in y to confirm, or pass --yes")
}

// ignores reports an error that --ignore-not-found lets pass: only the
// server's NotFound, never a failure whose text happens to say "not found".
func (o *deleteOptions) ignores(err error) bool {
	return o.ignoreNotFound && errors.Is(err, client.ErrNotFound)
}

// runDeleteConfigmap deletes a config by name using the ConfigClient
func runDeleteConfigmap(ctx context.Context, name string, opts *deleteOptions) error {
	apiClient, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return err
	}
	defer apiClient.Close()
	cc := client.NewConfigmapClient(apiClient)
	if err := cc.DeleteConfigmap(opts.namespace, name); err != nil {
		if opts.ignores(err) {
			fmt.Printf("Config %s/%s not found (ignored)\n", opts.namespace, name)
			return nil
		}
		return err
	}
	fmt.Printf("Config %s/%s deleted\n", opts.namespace, name)
	return nil
}

// runDeleteVolume deletes a volume by name using the VolumeClient.
// Honours the volume's reclaimPolicy (driver decides whether the
// underlying storage is destroyed); used by the `rune delete <name>`
// shorthand chain.
func runDeleteVolume(name string, opts *deleteOptions, volume volumeDeleteOptions) error {
	apiClient, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return err
	}
	defer apiClient.Close()
	err = deleteVolume(client.NewVolumeClient(apiClient), opts.namespace, name, volume, os.Stdin, isInteractive())
	if err != nil && opts.ignores(err) {
		fmt.Printf("Volume %s/%s not found (ignored)\n", opts.namespace, name)
		return nil
	}
	return err
}

// runDeleteStorageClass deletes a cluster-scoped StorageClass by name
// using the StorageClassClient. Used by the `rune delete <name>`
// shorthand chain.
func runDeleteStorageClass(ctx context.Context, name string, opts *deleteOptions) error {
	apiClient, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return err
	}
	defer apiClient.Close()
	scc := client.NewStorageClassClient(apiClient)
	// `rune delete --force` is the existing knob users learn to reach for
	// when a delete is blocked by dependents; thread it through as the
	// StorageClass cascade flag so the shorthand stays consistent with
	// the `rune storageclass delete --cascade` form.
	if err := scc.DeleteStorageClass(name, opts.force); err != nil {
		if opts.ignores(err) {
			fmt.Printf("StorageClass %s not found (ignored)\n", name)
			return nil
		}
		return err
	}
	fmt.Printf("StorageClass %s deleted\n", name)
	return nil
}

// outputDeleteTable outputs deletion operations in a formatted table
func outputDeleteTable(operations []*generated.DeletionOperation, opts *listOptions) error {
	// Create and configure the table renderer
	table := NewResourceTable()
	table.ShowHeaders = !opts.noHeaders
	table.ShowLabels = opts.showLabels

	// Render the table
	return table.RenderDeletionOperations(operations)
}
