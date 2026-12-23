package startup

import (
	"fmt"
	"os"
	"path/filepath"

	observebackend "github.com/runestack/rune/pkg/observe/backend"

	"github.com/runestack/rune/internal/config"
	pb "github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/api/server"
	"github.com/runestack/rune/pkg/api/service"
	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/networking/vip"
	"github.com/runestack/rune/pkg/observe"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/orderedlog"
	"github.com/runestack/rune/pkg/types"
	watchsvc "github.com/runestack/rune/pkg/watch"
	"google.golang.org/grpc"
)

// mustPrepareControlPlane builds the OrderedLog, VIP allocator, watch server,
// event log and observability store, then the API server and the orchestrator
// inside it. Those two are not started: the node is built from them first,
// and they start with its wiring (see mustStartControlPlane).
//
// olog and the event recorder wrap the SAME *badger.DB the store owns, so
// the closer stack must tear them down before the store (see closerStack).
func mustPrepareControlPlane(b *boot, cp *controlPlane) *controlPlane {
	ctx := b.ctx
	logger := b.logger
	closers := b.closers
	stateStore := cp.store
	appCfg := cp.cfg

	// Token-based auth is always enabled in MVP
	logger.Info("Authentication enabled (token-based)")

	// Open the in-process OrderedLog before the API server so we can
	// register the WatchService alongside the other gRPC services.
	bs, ok := stateStore.(*store.BadgerStore)
	if !ok {
		logger.Error("State store is not a *BadgerStore", log.Str("type", fmt.Sprintf("%T", stateStore)))
		os.Exit(1)
	}
	olog := orderedlog.NewBadgerBackend(bs.DB(), orderedlog.BackendOptions{
		Logger:     logger.WithComponent("orderedlog"),
		AwaitWrite: bs.Disk().AwaitWrite,
	})
	if err := olog.Open(); err != nil {
		logger.Error("Failed to open orderedlog", log.Err(err))
		os.Exit(1)
	}
	// Must close BEFORE the state store: same *badger.DB.
	closers.push("orderedlog", func() { olog.Close() })

	// Construct the cluster VIP allocator (RUNE-040). Bootstrapping the
	// CIDR through the OrderedLog is idempotent — re-running with the
	// same CIDR succeeds; a different CIDR after first bootstrap is
	// rejected to protect the persisted ClusterNetwork state.
	vipAllocator, err := vip.New(olog, vip.Options{
		CIDR:   b.flags.ClusterCIDR,
		Logger: logger.WithComponent("vip-allocator"),
	})
	if err != nil {
		logger.Error("Failed to create VIP allocator", log.Err(err))
		os.Exit(1)
	}
	if err := vipAllocator.Bootstrap(ctx); err != nil {
		logger.Error("Failed to bootstrap cluster network", log.Err(err), log.Str("cidr", b.flags.ClusterCIDR))
		os.Exit(1)
	}
	closers.push("vip-allocator", func() { vipAllocator.Close() })

	watchServer := watchsvc.NewServer(olog, logger)
	closers.push("watch-server", func() { watchServer.Close() })

	watchRegistrar := func(reg grpc.ServiceRegistrar) {
		pb.RegisterWatchServiceServer(reg, watchServer)
	}

	// Construct the persisted event log (RUNE-126 Phase 2). Sits on the
	// shared Badger handle under its own `events/...` keyspace — no
	// OrderedLog/Raft coupling; events are observability, not consensus.
	eventLog, err := events.NewRecorder(bs.DB(), logger, events.Options{CheckWrite: bs.Disk().CheckWrite})
	if err != nil {
		logger.Error("Failed to construct event log", log.Err(err))
		os.Exit(1)
	}

	// Build the API server (with WatchService registered).
	// Fold reconciled UI flags onto the typed config so buildServerOptions
	// can map a single struct into server.WithUI (RUNE-200). Handoff knobs
	// have no flags and ride the runefile/config defaults.
	appCfg.UI.Enabled = b.flags.UIEnabled
	appCfg.UI.RequireTLS = b.flags.UIRequireTLS
	if b.flags.UIPath != "" {
		appCfg.UI.Path = b.flags.UIPath
	}

	// Native observability (RuneSight). When [observability] is enabled, build
	// the configured log store once and share it between the ObserveService
	// (query + ingest) and the agent forwarder (in-process ingest). Disabled
	// (the default) leaves observeStore nil; the ObserveService then reports
	// enabled=false and `rune logs` stays on the live ephemeral stream.
	var observeStore observe.LogStore
	if appCfg != nil && appCfg.Observability.Enabled {
		observeStore, err = buildObserveStore(appCfg, b.flags.DataDir, bs.Disk().CheckWrite, logger)
		if err != nil {
			logger.Error("Failed to construct observability store", log.Err(err))
			os.Exit(1)
		}
		logger.Info("Native observability enabled",
			log.Str("backend", observeStore.Capabilities().Backend))
	}

	serverOpts := buildServerOptions(b.flags.GRPCAddr, b.flags.HTTPAddr, stateStore, appCfg, logger, b.identity.NodeID, nodeLabels(b.identity, b.flags.NodeRole), vipAllocator, vipAllocator, eventLog, observeStore, watchRegistrar)
	if stager := newUpgradeStager(b.flags.DataDir, b.identity.NodeID, eventLog, logger); stager != nil {
		stager.RecordInterrupted()
		serverOpts = append(serverOpts, server.WithUpgradeStager(stager))
		go watchUpgradeResult(b.ctx, eventLog, b.identity.NodeID, reportedPath(stager.DataDir), logger.WithComponent("upgrade-result-watch"))
	}
	var tlsCfg config.TLS
	if appCfg != nil {
		tlsCfg = appCfg.Server.TLS
	}
	tlsOpts, err := serverTLSOptions(tlsCfg, b.flags.GRPCRequireTLS, b.flags.DataDir, logger)
	if err != nil {
		logger.Error("Failed to configure server TLS", log.Err(err))
		os.Exit(1)
	}
	apiServer, err := server.New(append(serverOpts, tlsOpts...)...)
	if err != nil {
		logger.Error("Failed to create API server", log.Err(err))
		os.Exit(1)
	}

	if err := apiServer.Prepare(); err != nil {
		logger.Error("Failed to prepare API server", log.Err(err))
		os.Exit(1)
	}

	cp.events = eventLog
	cp.olog = olog
	cp.vip = vipAllocator
	cp.observe = observeStore
	cp.api = apiServer
	return cp
}

// mustStartControlPlane starts the orchestrator with the node's wiring and
// begins serving the API. It runs before the agent starts rather than after,
// because the agent mounts volumes as it starts, which can take minutes, and
// a container that uses none need not wait for that.
func mustStartControlPlane(b *boot, cp *controlPlane, w wiring.Node) {
	// Before anything can create a container, and after the writes that end
	// runed if they fail.
	store.DiskGuardOf(cp.store).Start()
	if err := cp.api.Start(w); err != nil {
		b.logger.Error("Failed to start API server", log.Err(err))
		os.Exit(1)
	}
}

func buildServerOptions(grpcAddress, httpAddress string, st store.Store, appCfg *config.Config, logger log.Logger, nodeID string, labels map[string]string, netSP service.NetworkStatusProvider, vipAlloc service.VIPAllocator, eventLog events.EventLog, observeStore observe.LogStore, extraRegistrars ...func(grpc.ServiceRegistrar)) []server.Option {
	opts := []server.Option{
		server.WithGRPCAddr(grpcAddress),
		server.WithHTTPAddr(httpAddress),
		server.WithStore(st),
		server.WithLogger(logger),
	}
	if !types.IsEdgeNode(labels) {
		opts = append(opts, server.WithNoIngress())
	}
	// Threaded here so every instance is stamped with the real node ID
	// rather than a placeholder.
	if nodeID != "" {
		opts = append(opts, server.WithNodeID(nodeID))
	}
	if eventLog != nil {
		opts = append(opts, server.WithEventLog(eventLog))
	}
	if observeStore != nil {
		opts = append(opts, server.WithObserveStore(observeStore))
	}
	// Token-based auth (MVP)
	opts = append(opts, server.WithAuth(nil))
	if netSP != nil {
		opts = append(opts, server.WithNetworkStatusProvider(netSP))
	}
	if vipAlloc != nil {
		opts = append(opts, server.WithVIPAllocator(vipAlloc))
	}
	// Thread per-driver storage config from the runefile
	// through to the orchestrator (e.g. local.localVolumeRoot,
	// local-host.hostPathAllowlist).
	if appCfg != nil && len(appCfg.Storage.Drivers) > 0 {
		opts = append(opts, server.WithStorageDriverConfigs(appCfg.Storage.Drivers))
	}
	// Thread typed [storage] knobs (defaultStorageClass,
	// preserveOnDelete) through to the volume controller. Each is
	// only set when the operator explicitly supplied it; nil/false
	// preserve the built-in defaults.
	if appCfg != nil && appCfg.Storage.DefaultStorageClass != nil {
		opts = append(opts, server.WithStorageDefaultStorageClass(appCfg.Storage.DefaultStorageClass))
	}
	if appCfg != nil && appCfg.Storage.PreserveOnDelete {
		opts = append(opts, server.WithStoragePreserveOnDelete(true))
	}
	// Resolver for `secret:...` refs in StorageClass / Volume parameters.
	// See RUNE-200 PR 3 — drivers receive plaintext via OpContext.Parameters
	// regardless of where the ref lives in the parameter chain.
	opts = append(opts, server.WithStorageSecretLookup(newStoreSecretLookup(st)))
	// Embedded dashboard + gRPC-Web transcoder (RUNE-200).
	if appCfg != nil {
		opts = append(opts, server.WithUI(server.UIOptions{
			Enabled:        appCfg.UI.Enabled,
			Path:           appCfg.UI.Path,
			HandoffEnabled: appCfg.UI.HandoffEnabled,
			HandoffTTL:     appCfg.UI.HandoffTTL,
			RequireTLS:     appCfg.UI.RequireTLS,
		}))
		// RUNE-201 session lifetimes (zero fields keep defaults).
		opts = append(opts, server.WithSession(server.SessionOptions{
			AccessTTL:   appCfg.Auth.SessionAccessTTL,
			RefreshTTL:  appCfg.Auth.SessionRefreshTTL,
			GraceWindow: appCfg.Auth.SessionGraceWindow,
		}))
	}
	for _, r := range extraRegistrars {
		opts = append(opts, server.WithExtraGRPCRegistrar(r))
	}
	return opts
}

// buildObserveStore constructs the native observability (RuneSight) log store
// from the runefile [observability] block (plan §5). Only called when
// observability is enabled. An empty/embedded backend yields the in-process
// store; clickhouse/loki yield the optional-sink skeletons.
func buildObserveStore(appCfg *config.Config, dataDir string, checkWrite func() error, logger log.Logger) (observe.LogStore, error) {
	o := appCfg.Observability
	// Persist the embedded store to node-local disk under the runed data dir
	// so logs survive a restart; empty dataDir => in-memory only.
	var embeddedDir string
	if dataDir != "" {
		embeddedDir = filepath.Join(dataDir, "observe")
		if b := observebackend.Backend(o.Backend); b == "" || b == observebackend.BackendEmbedded {
			// The store keeps logs in memory if it can't use the directory.
			if err := privateDir(logger, embeddedDir); err != nil {
				logger.Warn("Could not prepare the log directory", log.Str("path", embeddedDir), log.Err(err))
			}
		}
	}
	return observebackend.Open(observebackend.Backend(o.Backend), observebackend.Options{
		Embedded: observebackend.EmbeddedConfig{
			RetentionDays: o.RetentionDays,
			Dir:           embeddedDir,
			CheckWrite:    checkWrite,
		},
		Loki: observebackend.LokiConfig{
			BaseURL:  o.Loki.URL,
			TenantID: o.Loki.TenantID,
		},
		ClickHouse: observebackend.ClickHouseConfig{
			DSN:           o.ClickHouse.DSN,
			Database:      o.ClickHouse.Database,
			Table:         o.ClickHouse.Table,
			RetentionDays: o.RetentionDays,
			AutoMigrate:   o.ClickHouse.AutoMigrate,
			StoragePolicy: o.ClickHouse.StoragePolicy,
			S3Volume:      o.ClickHouse.S3Volume,
			HotDays:       o.ClickHouse.HotDays,
		},
		Logger: logger.WithComponent("observe"),
	})
}
