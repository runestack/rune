package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"sort"
	"syscall"
	"time"

	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	resourceWatcher "github.com/runestack/rune/pkg/cli/watcher"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/cobra"
)

type getOptions struct {
	cmdOptions

	// Get command flags
	allNamespaces  bool
	outputFormat   string
	watchResources bool
	labelSelector  string
	fieldSelector  string
	sortBy         string
	limit          int
	watchTimeout   string
	serviceName    string

	// showFailed includes Failed-instance tombstones (preserved containers
	// from prior restart cycles, kept around for postmortem) in `rune get
	// instances` output. They're hidden by default so the listing only
	// shows the live instance set.
	showFailed bool

	// forResource narrows `rune get events` to a single resource
	// expressed as "<kind>/<name>". Empty (the default) lists every
	// recent event in the namespace.
	forResource string
}

// Resource type abbreviations
var resourceAliases = map[string]string{
	// Full names
	"service":    "service",
	"services":   "service",
	"instance":   "instance",
	"instances":  "instance",
	"namespace":  "namespace",
	"namespaces": "namespace",
	"job":        "job",
	"jobs":       "job",
	"config":     "config",
	"configs":    "config",
	"secret":     "secret",
	"secrets":    "secret",
	// Networking resources
	"ingress":     "ingress",
	"ingresses":   "ingress",
	"network":     "network",
	"netpolicy":   "netpolicy",
	"netpolicies": "netpolicy",
	// Abbreviations
	"svc":        "service",
	"inst":       "instance",
	"ns":         "namespace",
	"cfg":        "config",
	"configmap":  "configmap",
	"configmaps": "configmap",
	"ing":        "ingress",
	"netpol":     "netpolicy",
	// Storage resources
	"volume":         "volume",
	"volumes":        "volume",
	"vol":            "volume",
	"storageclass":   "storageclass",
	"storageclasses": "storageclass",
	"sc":             "storageclass",
	"snapshot":       "snapshot",
	"snapshots":      "snapshot",
	"snap":           "snapshot",
	// Observability resources (RUNE-126 Phase 2)
	"event":  "event",
	"events": "event",
	"ev":     "event",
}

// getCmd represents the get command
func newGetCmd() *cobra.Command {
	opts := &getOptions{}
	cmd := &cobra.Command{
		Use:   "get <resource-type> [resource-name] [flags]",
		Short: "Display one or many resources",
		Long: `Display one or many resources.
	The resource types include:
	* services (svc)
	* instances (inst)
	* namespaces (ns)
	* configmaps (cfg)
	* secrets
	* ingresses (ing)        - services with spec.expose.host
	* netpolicies (netpol)   - services with a networkPolicy block
	* network                - cluster network state (CIDR, VIP allocations)`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.namespace = effectiveCmdNS(opts.namespace)
			return runGet(cmd, args, opts)
		},
		Example: `  # List all services in the current namespace
	rune get services
	
	# List a specific service in YAML format
	rune get service my-service --output=yaml
	
	# List all services in all namespaces
	rune get services --all-namespaces
	
	# List services with real-time updates
	rune get services --watch
	
	# List services filtered by labels
	rune get services --selector=app=backend`,
	}

	// Local flags for the get command
	cmd.Flags().StringVarP(&opts.namespace, "namespace", "n", "", "Namespace to list resources from")
	cmd.Flags().BoolVarP(&opts.allNamespaces, "all-namespaces", "A", false, "List resources across all namespaces")
	cmd.Flags().StringVarP(&opts.outputFormat, "output", "o", "table", "Output format (table, json, yaml)")
	cmd.Flags().BoolVarP(&opts.watchResources, "watch", "w", false, "Watch for changes and update in real-time")
	cmd.Flags().StringVarP(&opts.labelSelector, "selector", "l", "", "Filter resources by label selector (e.g., app=frontend)")
	cmd.Flags().StringVar(&opts.fieldSelector, "field-selector", "", "Filter resources by field selector (e.g., status=running)")
	cmd.Flags().StringVar(&opts.sortBy, "sort-by", "name", "Sort resources by field (name, creationTime, status)")
	cmd.Flags().BoolVar(&opts.showLabels, "show-labels", false, "Show labels as the last column (table output only)")
	cmd.Flags().BoolVar(&opts.noHeaders, "no-headers", false, "Don't print headers for table output")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "Maximum number of resources to list (0 for unlimited)")
	cmd.Flags().StringVar(&opts.watchTimeout, "timeout", "", "Timeout for watch operations (e.g., 30s, 5m, 1h) - default is no timeout")
	cmd.Flags().BoolVar(&opts.showFailed, "show-failed", false, "Include Failed-instance tombstones (preserved containers awaiting retention GC) in `rune get instances` output")
	cmd.Flags().StringVar(&opts.serviceName, "service-name", "", "Filter instances by service name")
	cmd.Flags().StringVar(&opts.forResource, "for", "", "For `rune get events`: narrow to one resource, e.g. instance/flo-0")

	// Remove api-key flag; token comes from config/env
	cmd.Flags().StringVar(&opts.addressOverride, "api-server", "", "Address of the API server")

	return cmd
}

func init() { rootCmd.AddCommand(newGetCmd()) }

// runGet is the main entry point for the get command
func runGet(cmd *cobra.Command, args []string, opts *getOptions) error {
	// Resolve resource type from the first argument
	resourceType, err := resolveResourceType(args[0])
	if err != nil {
		return err
	}

	// Get resource name if provided
	var resourceName string
	if len(args) > 1 {
		resourceName = args[1]
	}

	// Create API client
	apiClient, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return fmt.Errorf("failed to connect to API server: %w", err)
	}
	defer apiClient.Close()

	// Process the request based on resource type
	switch resourceType {
	case "service":
		return handleServiceGet(cmd, opts, resourceName)
	case "instance":
		return handleInstanceGet(cmd, opts, resourceName)
	case "namespace":
		return handleNamespaceGet(cmd, opts, resourceName)
	case "ns":
		return handleNamespaceGet(cmd, opts, resourceName)
	case "secret":
		return handleSecretGet(cmd, opts, resourceName)
	case "configmap":
		return handleConfigmapGet(cmd, opts, resourceName)
	case "ingress":
		return handleIngressGet(cmd, opts, resourceName)
	case "network":
		return handleNetworkGet(cmd, opts, resourceName)
	case "netpolicy":
		return handleNetpolicyGet(cmd, opts, resourceName)
	case "volume":
		return handleVolumeGet(cmd, opts, resourceName)
	case "storageclass":
		return handleStorageClassGet(cmd, opts, resourceName)
	case "snapshot":
		return handleSnapshotGet(cmd, opts, resourceName)
	case "event":
		return handleEventsGet(opts)
	default:
		return fmt.Errorf("unsupported resource type: %s", args[0])
	}
}

// handleIngressGet handles get operations for ingresses (services with spec.expose.host set).
// `rune get ingresses` lists exposed services in the current namespace.
// `rune get ingress <service>` shows TLS + cert detail for a single exposed service.
func handleIngressGet(cmd *cobra.Command, opts *getOptions, resourceName string) error {
	apiClient, cErr := createAPIClient(&opts.cmdOptions)
	if cErr != nil {
		return fmt.Errorf("failed to create API client: %w", cErr)
	}
	defer apiClient.Close()

	svcClient := client.NewServiceClient(apiClient)
	output := opts.outputFormat
	if output == "" || output == "table" {
		output = "table"
	}

	if resourceName != "" {
		svc, err := svcClient.GetService(opts.namespace, resourceName)
		if err != nil {
			return fmt.Errorf("failed to get service %s: %w", resourceName, err)
		}
		row, ok := projectIngressRow(svc)
		if !ok {
			return fmt.Errorf("service %s/%s is not exposed (no spec.expose.host)", svc.Namespace, serviceName(svc))
		}
		return writeIngressDetail(os.Stdout, row, output)
	}

	ns := opts.namespace
	if opts.allNamespaces {
		ns = "*"
	}
	svcs, err := svcClient.ListServices(ns, opts.labelSelector, opts.fieldSelector)
	if err != nil {
		return fmt.Errorf("failed to list services: %w", err)
	}
	rows := collectIngressRows(svcs)
	return writeIngressRows(os.Stdout, rows, output)
}

// handleNetworkGet renders the cluster network state (CIDR, VIP allocations).
// `rune get network` is the verb-first replacement for `rune admin network status`.
func handleNetworkGet(_ *cobra.Command, opts *getOptions, resourceName string) error {
	if resourceName != "" {
		return fmt.Errorf("network resource does not accept a name argument")
	}
	api, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return err
	}
	defer api.Close()
	ac := generated.NewAdminServiceClient(api.Conn())
	ctx, cancel := api.Context()
	defer cancel()
	resp, err := ac.NetworkStatus(ctx, &generated.NetworkStatusRequest{})
	if err != nil {
		return err
	}
	switch opts.outputFormat {
	case "json":
		b, _ := json.MarshalIndent(resp, "", "  ")
		fmt.Println(string(b))
		return nil
	default:
		return printNetworkStatus(resp)
	}
}

func printNetworkStatus(resp *generated.NetworkStatusResponse) error {
	if resp.Cidr == "" {
		fmt.Println("Cluster network not bootstrapped.")
		return nil
	}
	fmt.Printf("CIDR:             %s\n", resp.Cidr)
	fmt.Printf("Capacity:         %d usable IPs\n", resp.Capacity)
	fmt.Printf("Allocated:        %d\n", len(resp.Allocations))
	fmt.Printf("Free list size:   %d\n", resp.FreeListSize)
	fmt.Printf("Pending releases: %d (cooldown)\n", resp.PendingReleases)
	if len(resp.Allocations) > 0 {
		sort.Slice(resp.Allocations, func(i, j int) bool {
			return resp.Allocations[i].ServiceId < resp.Allocations[j].ServiceId
		})
		fmt.Println()
		fmt.Println("Allocations:")
		fmt.Printf("  %-40s %s\n", "SERVICE", "VIP")
		for _, a := range resp.Allocations {
			fmt.Printf("  %-40s %s\n", a.ServiceId, a.Vip)
		}
	}
	return nil
}

// handleNetpolicyGet handles get operations for ServiceNetworkPolicy.
// `rune get netpolicies` lists all services that have a networkPolicy block.
// `rune get netpolicy <service>` shows the compiled policy for that service.
func handleNetpolicyGet(_ *cobra.Command, opts *getOptions, resourceName string) error {
	api, err := createAPIClient(&opts.cmdOptions)
	if err != nil {
		return err
	}
	defer api.Close()
	svcClient := client.NewServiceClient(api)

	if resourceName != "" {
		svc, err := svcClient.GetService(opts.namespace, resourceName)
		if err != nil {
			return fmt.Errorf("get service %s: %w", resourceName, err)
		}
		out := explainService(svc)
		switch opts.outputFormat {
		case "json":
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		default:
			return printExplain(svc, out)
		}
	}

	ns := opts.namespace
	if opts.allNamespaces {
		ns = "*"
	}
	svcs, err := svcClient.ListServices(ns, opts.labelSelector, opts.fieldSelector)
	if err != nil {
		return fmt.Errorf("failed to list services: %w", err)
	}
	// Filter services that have a networkPolicy block.
	var filtered []*types.Service
	for _, s := range svcs {
		if s != nil && s.NetworkPolicy != nil {
			filtered = append(filtered, s)
		}
	}
	switch opts.outputFormat {
	case "json":
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(filtered)
	default:
		return printNetpolicyTable(filtered)
	}
}

func printNetpolicyTable(svcs []*types.Service) error {
	if len(svcs) == 0 {
		fmt.Println("No services with a network policy found.")
		return nil
	}
	fmt.Printf("%-15s %-30s %-15s %-15s\n", "NAMESPACE", "SERVICE", "INGRESS", "EGRESS")
	for _, s := range svcs {
		np := s.NetworkPolicy
		in := fmt.Sprintf("%d rule(s)", len(np.Ingress))
		eg := fmt.Sprintf("%d rule(s)", len(np.Egress))
		fmt.Printf("%-15s %-30s %-15s %-15s\n", emptyDash(s.Namespace), serviceName(s), in, eg)
	}
	return nil
}

// handleServiceGet handles get operations for services
func handleServiceGet(cmd *cobra.Command, opts *getOptions, resourceName string) error {
	apiClient, cErr := createAPIClient(&opts.cmdOptions)
	if cErr != nil {
		return fmt.Errorf("failed to create API client: %w", cErr)
	}
	defer apiClient.Close()

	serviceClient := client.NewServiceClient(apiClient)

	// If watch mode is enabled, handle watching
	if opts.watchResources {
		return watchServices(cmd.Context(), serviceClient, resourceName, opts)
	}

	// If a specific service name is provided, get that service.
	// `rune get service <name>` renders the same one-row table as the
	// list view; the deep "why is it stuck" view is `rune describe`
	// (RUNE-126).
	if resourceName != "" {
		service, err := serviceClient.GetService(opts.namespace, resourceName)
		if err != nil {
			return fmt.Errorf("failed to get service %s: %w", resourceName, err)
		}
		return outputResource([]*types.Service{service}, opts)
	}

	// Otherwise, list services based on the namespace flag
	var services []*types.Service
	var err error

	if opts.allNamespaces {
		// List services across all namespaces using the asterisk wildcard
		services, err = serviceClient.ListServices("*", opts.labelSelector, opts.fieldSelector)
		if err != nil {
			return fmt.Errorf("failed to list services across all namespaces: %w", err)
		}
	} else {
		services, err = serviceClient.ListServices(opts.namespace, opts.labelSelector, opts.fieldSelector)
		if err != nil {
			return fmt.Errorf("failed to list services: %w", err)
		}
	}

	// Sort services (client-side sorting is still fine)
	sortServices(services, opts.sortBy)

	// Apply limit if specified
	if opts.limit > 0 && len(services) > opts.limit {
		services = services[:opts.limit]
	}

	return outputResource(services, opts)
}

// handleInstanceGet handles get operations for instances
func handleInstanceGet(cmd *cobra.Command, opts *getOptions, resourceName string) error {
	apiClient, cErr := createAPIClient(&opts.cmdOptions)
	if cErr != nil {
		return fmt.Errorf("failed to create API client: %w", cErr)
	}
	defer apiClient.Close()

	instanceClient := client.NewInstanceClient(apiClient)

	// If watch mode is enabled, handle watching
	if opts.watchResources {
		return watchInstances(cmd.Context(), instanceClient, resourceName, opts)
	}

	// If a specific instance is named, get it. The argument may be a full
	// UUID, an instance NAME, or the abbreviated 8-hex id this command's own
	// table prints — GetInstance alone only accepts the full UUID, so fall
	// back to name/short-id resolution over the namespace's instances.
	if resourceName != "" {
		namespace := opts.namespace
		instance, err := instanceClient.GetInstance(namespace, resourceName)
		if err != nil {
			resolved, rerr := resolveInstanceByNameOrIDPrefix(instanceClient, namespace, resourceName)
			if rerr != nil {
				return rerr
			}
			instance = resolved
		}

		// Render a single instance
		if opts.outputFormat == "" {
			// Create table for a single instance
			table := NewResourceTable()
			table.RenderInstances([]*types.Instance{instance})
			return nil
		}

		// Handle JSON/YAML output for a single instance
		return outputResource([]*types.Instance{instance}, opts)
	}

	// Get all instances with optional filtering
	instances, err := instanceClient.ListInstances(opts.namespace, opts.serviceName, opts.labelSelector, opts.fieldSelector)
	if err != nil {
		return fmt.Errorf("failed to list instances: %w", err)
	}

	// Hide retention-bookkeeping rows from the default view: Failed-
	// instance tombstones (preserved containers awaiting GC) and Deleted
	// instances (already evicted by GC, store row still awaiting the
	// deleted-instance retention sweep). Operators see them with
	// --show-failed when actively debugging; the default is the live
	// instance set only.
	if !opts.showFailed {
		filtered := instances[:0]
		for _, inst := range instances {
			isFailedTombstone := inst.Status == types.InstanceStatusFailed && inst.FailedAt != nil
			isDeleted := inst.Status == types.InstanceStatusDeleted
			if isFailedTombstone || isDeleted {
				continue
			}
			filtered = append(filtered, inst)
		}
		instances = filtered
	}

	// Render the instances
	if opts.outputFormat == "" {
		// Create table with configured options
		table := NewResourceTable()
		table.AllNamespaces = opts.allNamespaces
		table.ShowLabels = opts.showLabels
		table.RenderInstances(instances)
		return nil
	}

	// Handle JSON/YAML output
	return outputResource(instances, opts)
}

// handleNamespaceGet handles get operations for namespaces
func handleNamespaceGet(cmd *cobra.Command, opts *getOptions, resourceName string) error {
	apiClient, cErr := createAPIClient(&opts.cmdOptions)
	if cErr != nil {
		return fmt.Errorf("failed to create API client: %w", cErr)
	}
	defer apiClient.Close()

	namespaceClient := client.NewNamespaceClient(apiClient)

	// If watch mode is enabled, handle watching
	if opts.watchResources {
		return watchNamespaces(cmd.Context(), namespaceClient, resourceName, opts)
	}

	// If a specific namespace name is provided, get that namespace
	if resourceName != "" {
		namespace, err := namespaceClient.GetNamespace(resourceName)
		if err != nil {
			return fmt.Errorf("failed to get namespace %s: %w", resourceName, err)
		}

		return outputResource([]*types.Namespace{namespace}, opts)
	}

	// Otherwise, list all namespaces
	namespaces, err := namespaceClient.ListNamespaces(nil, nil)
	if err != nil {
		return fmt.Errorf("failed to list namespaces: %w", err)
	}

	// Sort namespaces
	sortNamespaces(namespaces, opts.sortBy)

	// Apply limit if specified
	if opts.limit > 0 && len(namespaces) > opts.limit {
		namespaces = namespaces[:opts.limit]
	}

	return outputResource(namespaces, opts)
}

// handleSecretGet handles get operations for secrets
func handleSecretGet(cmd *cobra.Command, opts *getOptions, resourceName string) error {
	apiClient, cErr := createAPIClient(&opts.cmdOptions)
	if cErr != nil {
		return fmt.Errorf("failed to create API client: %w", cErr)
	}
	defer apiClient.Close()

	secretClient := client.NewSecretClient(apiClient)

	// If a specific secret name is provided, get that secret
	if resourceName != "" {
		namespace := opts.namespace
		secret, err := secretClient.GetSecret(namespace, resourceName)
		if err != nil {
			return fmt.Errorf("failed to get secret %s: %w", resourceName, err)
		}

		return outputResource([]*types.Secret{secret}, opts)
	}

	// Otherwise, list secrets based on the namespace flag
	var secrets []*types.Secret
	var lockReason string
	var err error

	if opts.allNamespaces {
		// List secrets across all namespaces using the asterisk wildcard
		secrets, lockReason, err = secretClient.ListSecretsWithLockReason("*", opts.labelSelector, opts.fieldSelector)
		if err != nil {
			return fmt.Errorf("failed to list secrets across all namespaces: %w", err)
		}
	} else {
		secrets, lockReason, err = secretClient.ListSecretsWithLockReason(opts.namespace, opts.labelSelector, opts.fieldSelector)
		if err != nil {
			return fmt.Errorf("failed to list secrets: %w", err)
		}
	}

	// stdout (table/json/yaml) stays just the resources; the server's own
	// explanation goes to stderr.
	printSecretListNote(os.Stderr, lockReason)

	// Apply limit if specified
	if opts.limit > 0 && len(secrets) > opts.limit {
		secrets = secrets[:opts.limit]
	}

	return outputResource(secrets, opts)
}

// printSecretListNote surfaces the server's explanation for data it couldn't
// fully return — a locked key, a wrong key for some records, or damaged records.
// Those are distinct cases, so the server's message is printed as-is rather than
// forced into one "locked" wording. Nothing is printed when there's nothing to
// explain.
func printSecretListNote(w io.Writer, reason string) {
	if reason == "" {
		return
	}
	fmt.Fprintf(w, "note: %s\n", reason)
}

// handleConfigmapGet handles get operations for configs
func handleConfigmapGet(cmd *cobra.Command, opts *getOptions, resourceName string) error {
	apiClient, cErr := createAPIClient(&opts.cmdOptions)
	if cErr != nil {
		return fmt.Errorf("failed to create API client: %w", cErr)
	}
	defer apiClient.Close()

	configmapClient := client.NewConfigmapClient(apiClient)

	// If a specific config name is provided, get that config
	if resourceName != "" {
		config, err := configmapClient.GetConfigmap(opts.namespace, resourceName)
		if err != nil {
			return fmt.Errorf("failed to get config %s: %w", resourceName, err)
		}

		return outputResource([]*types.Configmap{config}, opts)
	}

	// Otherwise, list configmaps based on the namespace flag
	var configmaps []*types.Configmap
	var err error

	if opts.allNamespaces {
		// List configs across all namespaces using the asterisk wildcard
		configmaps, err = configmapClient.ListConfigmaps("*", opts.labelSelector, opts.fieldSelector)
		if err != nil {
			return fmt.Errorf("failed to list configs across all namespaces: %w", err)
		}
	} else {
		configmaps, err = configmapClient.ListConfigmaps(opts.namespace, opts.labelSelector, opts.fieldSelector)
		if err != nil {
			return fmt.Errorf("failed to list configs: %w", err)
		}
	}

	// Apply limit if specified
	if opts.limit > 0 && len(configmaps) > opts.limit {
		configmaps = configmaps[:opts.limit]
	}

	return outputResource(configmaps, opts)
}

// watchServices watches services for changes
func watchServices(ctx context.Context, serviceClient resourceWatcher.ServiceWatcher, resourceName string, opts *getOptions) error {
	// Create and configure the resource watcher
	watcher := resourceWatcher.NewResourceWatcher()
	watcher.Namespace = opts.namespace
	watcher.AllNamespaces = opts.allNamespaces
	watcher.ResourceName = resourceName
	watcher.LabelSelector = opts.labelSelector
	watcher.FieldSelector = opts.fieldSelector
	watcher.ShowHeaders = !opts.noHeaders

	// Set timeout if specified
	if opts.watchTimeout != "" {
		if err := watcher.SetTimeout(opts.watchTimeout); err != nil {
			return err
		}
	}

	// Use default renderers for services
	watcher.SetResourceToRowsRenderer(resourceWatcher.DefaultServiceResourceToRows)
	watcher.SetEventRenderer(resourceWatcher.DefaultServiceEventRenderer)

	// Create adapter to convert ServiceWatcher to ResourceToWatch
	adapter := &resourceWatcher.ServiceWatcherAdapter{ServiceWatcher: serviceClient}

	// Start watching
	return watcher.Watch(ctx, adapter)
}

// watchNamespaces shows namespaces, and shows them again when they change, until
// Ctrl-C or the timeout.
func watchNamespaces(ctx context.Context, namespaceClient *client.NamespaceClient, resourceName string, opts *getOptions) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if opts.watchTimeout != "" {
		timeout, err := time.ParseDuration(opts.watchTimeout)
		if err != nil {
			return fmt.Errorf("invalid timeout value: %w", err)
		}
		// Not a deadline: the server would get it too, and could end the watch
		// with an error just before the timeout ends it here.
		defer time.AfterFunc(timeout, stop).Stop()
	}

	var fieldSelector map[string]string
	if resourceName != "" {
		fieldSelector = map[string]string{"name": resourceName}
	}
	watchCh, err := namespaceClient.WatchNamespaces(ctx, nil, fieldSelector)
	if err != nil {
		return fmt.Errorf("failed to watch namespaces: %w", err)
	}

	table := NewResourceTable()
	table.ShowHeaders = !opts.noHeaders
	table.ShowLabels = opts.showLabels

	namespaces := map[string]*types.Namespace{}
	// Events come in groups, above all the first ones: show each group once.
	show := time.After(namespaceWatchSettle)
	for {
		select {
		case <-ctx.Done():
			return nil
		case event, ok := <-watchCh:
			switch {
			case ctx.Err() != nil:
				return nil
			case !ok:
				return errors.New("the server ended the watch")
			case event.Error != nil:
				return fmt.Errorf("watch error: %w", event.Error)
			case event.EventType == "DELETED":
				delete(namespaces, event.Namespace.Name)
			default:
				namespaces[event.Namespace.Name] = event.Namespace
			}
			if show == nil {
				show = time.After(namespaceWatchSettle)
			}
		case <-show:
			show = nil
			list := slices.Collect(maps.Values(namespaces))
			sortNamespaces(list, "name") // a map has no order
			sortNamespaces(list, opts.sortBy)
			fmt.Print("\033[2J\033[H") // Clear screen
			if err := table.RenderNamespaces(list); err != nil {
				return err
			}
			fmt.Println("Watching namespaces... (press Ctrl+C to stop)")
		}
	}
}

const namespaceWatchSettle = 200 * time.Millisecond

// watchInstances watches instances for changes
func watchInstances(ctx context.Context, instanceClient resourceWatcher.InstanceWatcher, resourceName string, opts *getOptions) error {
	// Create and configure the resource watcher
	watcher := resourceWatcher.NewResourceWatcher()
	watcher.Namespace = opts.namespace
	watcher.AllNamespaces = opts.allNamespaces
	watcher.ResourceName = resourceName
	watcher.LabelSelector = opts.labelSelector
	watcher.FieldSelector = opts.fieldSelector
	watcher.ShowHeaders = !opts.noHeaders

	// Set timeout if specified
	if opts.watchTimeout != "" {
		if err := watcher.SetTimeout(opts.watchTimeout); err != nil {
			return err
		}
	}

	// Use default renderers for instances
	watcher.SetResourceToRowsRenderer(resourceWatcher.DefaultInstanceResourceToRows)
	watcher.SetEventRenderer(resourceWatcher.DefaultInstanceEventRenderer)

	// Create adapter to convert InstanceWatcher to ResourceToWatch
	adapter := &resourceWatcher.InstanceWatcherAdapter{InstanceWatcher: instanceClient}

	// Start watching
	return watcher.Watch(ctx, adapter)
}

// outputServicesTable outputs services in a formatted table
func outputServicesTable(services []*types.Service, opts *getOptions) error {
	// Create and configure the table renderer
	table := NewResourceTable()
	table.AllNamespaces = opts.allNamespaces
	table.Namespace = opts.namespace
	table.ShowHeaders = !opts.noHeaders
	table.ShowLabels = opts.showLabels

	// Render the table
	return table.RenderServices(services)
}

// outputInstancesTable outputs instances in a formatted table
func outputInstancesTable(instances []*types.Instance, opts *getOptions) error {
	// Create and configure the table renderer
	table := NewResourceTable()
	table.AllNamespaces = opts.allNamespaces
	table.Namespace = opts.namespace
	table.ShowHeaders = !opts.noHeaders
	table.ShowLabels = opts.showLabels

	// Render the table
	return table.RenderInstances(instances)
}

// outputNamespacesTable outputs namespaces in a formatted table
func outputNamespacesTable(namespaces []*types.Namespace, opts *getOptions) error {
	// Create and configure the table renderer
	table := NewResourceTable()
	table.ShowHeaders = !opts.noHeaders
	table.ShowLabels = opts.showLabels

	// Render the table
	return table.RenderNamespaces(namespaces)
}

// outputSecretsTable outputs secrets in a formatted table
func outputSecretsTable(secrets []*types.Secret, opts *getOptions) error {
	// Create and configure the table renderer
	table := NewResourceTable()
	table.AllNamespaces = opts.allNamespaces
	table.Namespace = opts.namespace
	table.ShowHeaders = !opts.noHeaders
	table.ShowLabels = opts.showLabels

	// Render the table
	return table.RenderSecrets(secrets)
}

// outputConfigmapsTable outputs configmaps in a formatted table
func outputConfigmapsTable(configmaps []*types.Configmap, opts *getOptions) error {
	// Create and configure the table renderer
	table := NewResourceTable()
	table.AllNamespaces = opts.allNamespaces
	table.Namespace = opts.namespace
	table.ShowHeaders = !opts.noHeaders
	table.ShowLabels = opts.showLabels

	// Render the table
	return table.RenderConfigmaps(configmaps)
}

// outputDeletionOperationsTable outputs deletion operations in a formatted table
func outputDeletionOperationsTable(operations []*generated.DeletionOperation, opts *getOptions) error {
	table := NewResourceTable()
	table.AllNamespaces = opts.allNamespaces
	table.Namespace = opts.namespace
	table.ShowHeaders = !opts.noHeaders

	return table.RenderDeletionOperations(operations)
}

// sortServices sorts services based on the specified sort field
func sortServices(services []*types.Service, sortField string) {
	switch sortField {
	case "name":
		sort.Slice(services, func(i, j int) bool {
			return services[i].Name < services[j].Name
		})
	case "creationTime", "age":
		sort.Slice(services, func(i, j int) bool {
			return services[i].Metadata.CreatedAt.Before(services[j].Metadata.CreatedAt)
		})
	case "status":
		sort.Slice(services, func(i, j int) bool {
			return string(services[i].Status) < string(services[j].Status)
		})
	}
}

// sortNamespaces sorts namespaces based on the specified sort field
func sortNamespaces(namespaces []*types.Namespace, sortField string) {
	switch sortField {
	case "name":
		sort.Slice(namespaces, func(i, j int) bool {
			return namespaces[i].Name < namespaces[j].Name
		})
	case "creationTime", "age":
		sort.Slice(namespaces, func(i, j int) bool {
			return namespaces[i].CreatedAt.Before(namespaces[j].CreatedAt)
		})
	}
}
