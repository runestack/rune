package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	grpc_middleware "github.com/grpc-ecosystem/go-grpc-middleware"
	"github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/auth"
	grpc_recovery "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/recovery"
	grpc_validator "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/validator"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/api/service"
	"github.com/runestack/rune/pkg/api/session"
	"github.com/runestack/rune/pkg/authz"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/observe/alerting"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/releasectl"
	"github.com/runestack/rune/pkg/runner/manager"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/spf13/viper"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

// APIServer represents the gRPC API server for Rune.
type APIServer struct {
	options *Options
	logger  log.Logger

	// allowRemoteAdmin is read from viper once at construction and never again:
	// the admin interceptor runs on every admin request, and reading viper there
	// races the admin registry RPCs' viper.Set/WriteConfig (a concurrent map read
	// and write). A restart is required to change it anyway.
	allowRemoteAdmin bool

	// Core services
	namespaceService    *service.NamespaceService
	serviceService      *service.ServiceService
	instanceService     *service.InstanceService
	logService          *service.LogService
	execService         *service.ExecService
	portForwardService  *service.PortForwardService
	healthService       *service.HealthService
	secretService       *service.SecretService
	configService       *service.ConfigmapService
	authService         *service.AuthService
	adminService        *service.AdminService
	auditService        *service.AuditService
	storageClassService *service.StorageClassService
	volumeService       *service.VolumeService
	snapshotService     *service.SnapshotService
	describeService     *service.DescribeService
	eventService        *service.EventService
	releaseService      *service.ReleaseService
	observeService      *service.ObserveService

	// alerter is the RuneSight alert evaluation loop (nil when observability
	// is disabled). Stopped in stop().
	alerter *alerting.Alerter

	// gRPC server
	grpcServer *grpc.Server
	// grpcListenAddr is where gRPC actually bound, which grpcBindAddr may
	// have narrowed to loopback; the exec bridge dials it.
	grpcListenAddr string

	// HTTP server for the embedded dashboard + gRPC-Web transcoder (RUNE-200)
	httpServer *http.Server

	// handoff backs the `rune ui` CLI token-handoff flow (RUNE-200).
	handoff *handoffStore

	// refresh implements RUNE-201 refresh-token rotation (held here so its
	// in-memory grace cache persists across requests). Shared by the browser
	// HTTP cookie endpoint and the CLI gRPC AuthService.Refresh RPC.
	refresh *session.Manager

	// State store
	store store.Store

	// Orchestrator
	orchestrator orchestrator.Orchestrator

	// Shutdown channel
	shutdownCh chan struct{}

	// Wait group for server goroutines
	wg sync.WaitGroup

	// Ensures Stop is idempotent (signal handler + main may both call it).
	stopOnce sync.Once
	stopErr  error

	// Runner manager
	runnerManager *manager.RunnerManager

	// prepared and started record that Prepare has run and Start has begun.
	prepared, started bool
}

// New creates a new API server with the given options.
func New(opts ...Option) (*APIServer, error) {
	options := DefaultOptions()
	for _, opt := range opts {
		opt(options)
	}

	logger := options.Logger
	if logger == nil {
		logger = log.GetDefaultLogger().WithComponent("api-server")
	}

	runnerManager := options.RunnerManager
	if runnerManager == nil {
		runnerManager = manager.NewRunnerManager(logger)
	}

	// Initialize the basic server with options
	server := &APIServer{
		options:          options,
		logger:           logger,
		store:            options.Store,
		orchestrator:     options.Orchestrator,
		shutdownCh:       make(chan struct{}),
		runnerManager:    runnerManager,
		allowRemoteAdmin: viper.GetBool("auth.allow_remote_admin"),
	}

	return server, nil
}

// Prepare builds the orchestrator and the services without starting either:
// nothing reconciles and nothing is served until Start. In between, the
// caller builds the node wiring Start needs, parts of which need the
// orchestrator to exist. Calling it again does nothing.
func (s *APIServer) Prepare() error {
	if s.prepared {
		return nil
	}
	// Ensure we have required dependencies
	if s.store == nil {
		return fmt.Errorf("state store is required")
	}

	s.logger.Info("Starting Rune Server")

	// Seed the built-ins (idempotent) and warn about any legacy "all"-named
	// policy or namespace.
	if err := seedAndWarn(context.Background(), s.store, s.logger); err != nil {
		return err
	}

	// Initialize the runner manager
	if err := s.runnerManager.Initialize(); err != nil {
		s.logger.Warn("Error initializing runners", log.Err(err))
	}
	// Hand the runners this node's identity before anything reconciles,
	// so instances reconstructed from container labels carry the same
	// node ID the instance controller writes.
	if s.options.NodeID != "" {
		s.runnerManager.SetNodeID(s.options.NodeID)
	}

	// Initialize orchestrator if not provided
	if s.orchestrator == nil {
		var err error

		// Honour runefile-supplied storage driver configs when we
		// build the orchestrator internally; fall back to the
		// default constructor when none were supplied so existing
		// callers keep their previous behaviour.
		if len(s.options.StorageDriverConfigs) > 0 ||
			s.options.StorageDefaultStorageClass != nil ||
			s.options.StoragePreserveOnDelete ||
			s.options.StorageSecretLookup != nil ||
			s.options.NodeID != "" ||
			s.options.EventLog != nil {
			s.orchestrator, err = orchestrator.NewOrchestrator(orchestrator.OrchestratorOptions{
				Store:                   s.store,
				Logger:                  s.logger,
				RunnerManager:           s.runnerManager,
				StorageDriverConfigs:    s.options.StorageDriverConfigs,
				DefaultStorageClass:     s.options.StorageDefaultStorageClass,
				StoragePreserveOnDelete: s.options.StoragePreserveOnDelete,
				StorageSecretLookup:     s.options.StorageSecretLookup,
				NodeID:                  s.options.NodeID,
				EventLog:                s.options.EventLog,
			})
		} else {
			s.orchestrator, err = orchestrator.NewDefaultOrchestrator(s.store, s.logger, s.runnerManager)
		}
		if err != nil {
			return fmt.Errorf("failed to create orchestrator: %w", err)
		}
	}

	// Install payload admission on the orchestrator's Create/UpdateService.
	// This is the choke point every entry point shares — the RBAC
	// interceptor only sees inbound RPCs, so `rune cast` (ReleaseService,
	// applying in-process) would otherwise skip the services.privileged
	// gate entirely. Gated on EnableAuth because with auth off nothing
	// stamps a subject and the gate would deny every privileged write.
	var admissionGate *authz.Gate
	if s.options.EnableAuth {
		admissionGate = authz.NewGate(authz.NewStoreAuthorizer(s.store))
		s.orchestrator.SetAdmission(admissionGate)
	}

	// Create service implementations
	s.namespaceService = service.NewNamespaceService(s.store, s.logger)
	s.serviceService = service.NewServiceService(s.store, s.orchestrator, s.runnerManager, s.logger)
	s.instanceService = service.NewInstanceService(s.store, s.runnerManager, s.logger)
	s.instanceService.SetBindsVolumes(s.orchestrator.BindsVolumes)
	s.logService = service.NewLogService(s.store, s.logger, s.orchestrator)
	s.execService = service.NewExecService(s.logger, s.orchestrator)
	// control_plane port-forwarding (for `rune ui`) dials runed's own HTTP
	// listener; only available when the dashboard HTTP server is enabled.
	controlPlaneAddr := ""
	if s.options.UI.Enabled {
		controlPlaneAddr = loopbackDialAddr(s.options.HTTPAddr)
	}
	s.portForwardService = service.NewPortForwardService(s.logger, s.orchestrator, controlPlaneAddr)
	s.healthService = service.NewHealthService(s.store, s.runnerManager, s.logger)
	s.healthService.AddWarnings(store.DiskGuardOf(s.store).Warnings)
	s.healthService.AddWarnings(s.store.GetOpts().KEKGate.Warnings)
	for _, source := range s.options.Warnings {
		s.healthService.AddWarnings(source)
	}
	s.secretService = service.NewSecretService(s.store, s.logger)
	s.configService = service.NewConfigmapService(s.store, s.logger)
	// RUNE-201: construct the shared refresh manager before AuthService so the
	// gRPC Refresh RPC and the HTTP cookie endpoint drive the same grace cache.
	s.ensureRefreshManager()
	s.authService = service.NewAuthService(s.store, s.logger)
	s.authService.SetRefreshManager(s.refresh)
	s.adminService = service.NewAdminService(s.store, s.logger)
	s.auditService = service.NewAuditService(s.store, s.logger)
	s.storageClassService = service.NewStorageClassService(s.store, s.logger)
	s.volumeService = service.NewVolumeService(s.store, s.logger,
		service.WithDriverConfigs(s.options.StorageDriverConfigs))
	s.snapshotService = service.NewSnapshotService(s.store, s.logger,
		service.WithSnapshotDriverConfigs(s.options.StorageDriverConfigs))
	// Volume parameters can reference another namespace's snapshot or
	// secret; the RBAC interceptor sees only the volume's own namespace.
	s.volumeService.SetAdmission(admissionGate)
	s.snapshotService.SetAdmission(admissionGate)
	s.describeService = service.NewDescribeService(s.store, s.options.EventLog, s.logger)
	s.eventService = service.NewEventService(s.options.EventLog, s.logger)
	// Stateful runeset releases (RUNESET_STATEFUL_RELEASES.md). The controller
	// needs the live orchestrator (constructed just above) + store + logger, so
	// it's wired here alongside the other services rather than in main.go.
	s.releaseService = newReleaseService(s.orchestrator, s.store, s.volumeService, admissionGate, s.options.preservesLocalVolumes(), s.logger)

	// Native observability (RuneSight). A nil ObserveStore means the
	// runefile [observability] block was absent or disabled; the service
	// still registers but reports enabled=false so clients fall back to the
	// live ephemeral log stream. Saved views persist in the state store and
	// work regardless of which log backend (if any) is wired.
	s.observeService = service.NewObserveService(s.options.ObserveStore, repos.NewSavedViewRepo(s.store), s.logger)
	// The alerter evaluates stored alert rules against the log store and
	// notifies on transitions (Rune events + templated webhooks). Only
	// meaningful with a log backend; rule/channel CRUD rides along with it.
	if s.options.ObserveStore != nil {
		alertRules := repos.NewAlertRuleRepo(s.store)
		alertChannels := repos.NewChannelRepo(s.store)
		s.alerter = alerting.New(alerting.Options{
			Store:    s.options.ObserveStore,
			Rules:    alertRules,
			Channels: alertChannels,
			Events:   s.options.EventLog,
			Secrets:  alerting.SecretLookup(s.options.StorageSecretLookup),
			Logger:   s.logger,
		})
		s.observeService.SetAlerting(alertRules, alertChannels, s.alerter)
	}

	if s.options.UpgradeStager != nil {
		s.adminService.SetUpgradeStager(s.options.UpgradeStager)
	}
	if s.options.NetworkStatusProvider != nil {
		s.adminService.SetNetworkStatusProvider(s.options.NetworkStatusProvider)
	}
	s.serviceService.SetNoIngress(s.options.NoIngress)
	s.releaseService.SetNoIngress(s.options.NoIngress)
	s.describeService.SetNoIngress(s.options.NoIngress)
	if s.options.VIPAllocator != nil {
		s.serviceService.SetVIPAllocator(s.options.VIPAllocator)
	}

	s.prepared = true
	return nil
}

// Start prepares the server if Prepare has not run, starts the orchestrator
// with node, and begins serving. node is complete by then, because the
// orchestrator may create a container as soon as it starts, and so may an
// API call.
func (s *APIServer) Start(node wiring.Node) error {
	if err := s.Prepare(); err != nil {
		return err
	}

	s.started = true
	if s.alerter != nil {
		s.alerter.Start(context.Background())
	}

	if err := s.orchestrator.Start(context.Background(), node); err != nil {
		return fmt.Errorf("failed to start orchestrator: %w", err)
	}

	// Start gRPC server
	if err := s.startGRPCServer(); err != nil {
		return fmt.Errorf("failed to start gRPC server: %w", err)
	}

	// Start the dashboard HTTP serving layer (RUNE-200). Disabled installs
	// (ui.enabled=false / headless) skip it entirely — no HTTP listener, no
	// /ui, no /grpc transcoder.
	if s.options.UI.Enabled {
		if err := s.startHTTPServer(); err != nil {
			return fmt.Errorf("failed to start dashboard HTTP server: %w", err)
		}
	}

	// Background sweep of expired tokens (RUNE-201). Runs regardless of UI,
	// since access tokens / grants are minted whenever refresh is used.
	s.startTokenGC()

	// SIGINT/SIGTERM are handled by cmd/runed (setupSignalContext) which
	// calls Stop() after ctx cancellation. Do not register a second
	// handler here — duplicate handlers race on GracefulStop and appear
	// to hang on Ctrl+C.

	return nil
}

// newReleaseService wires the release controller's hooks. A dropped hook
// fails no cast, it just stops checking, so the wiring lives here, where a
// test reaches it.
func newReleaseService(orch orchestrator.Orchestrator, st store.Store, volumes *service.VolumeService, gate *authz.Gate, preserveLocalVolumes bool, logger log.Logger) *service.ReleaseService {
	c := releasectl.NewController(orch, st, logger)
	// Admit the whole release up front (see Controller.SetAdmission): the
	// orchestrator gate alone would deny mid-apply, and on --detach it
	// would deny inside a background goroutine.
	c.SetAdmission(gate)
	c.SetVolumeValidator(volumes.ValidateVolume)
	c.SetPreserveLocalVolumes(preserveLocalVolumes)
	return service.NewReleaseService(c, st, logger)
}

// startGRPCServer starts the gRPC server.
func (s *APIServer) startGRPCServer() error {
	// Create listener
	addr := s.grpcBindAddr()
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", addr, err)
	}
	s.grpcListenAddr = addr

	// Set up server options
	var opts []grpc.ServerOption

	// Add TLS if enabled
	if s.options.EnableTLS {
		creds, err := credentials.NewServerTLSFromFile(s.options.TLSCertFile, s.options.TLSKeyFile)
		if err != nil {
			return fmt.Errorf("failed to load TLS credentials: %w", err)
		}
		opts = append(opts, grpc.Creds(creds))
	}

	// Add middleware
	opts = append(opts, grpc.UnaryInterceptor(grpc_middleware.ChainUnaryServer(
		s.logUnaryInterceptor(),
		s.authUnaryInterceptor(),
		s.adminUnaryInterceptor(),
		s.rbacUnaryInterceptor(),
		s.diskUnaryInterceptor(),
		grpc_recovery.UnaryServerInterceptor(),
		grpc_validator.UnaryServerInterceptor(),
	)))

	opts = append(opts, grpc.StreamInterceptor(grpc_middleware.ChainStreamServer(
		s.logStreamInterceptor(),
		s.authStreamInterceptor(),
		s.rbacStreamInterceptor(),
		grpc_recovery.StreamServerInterceptor(),
		grpc_validator.StreamServerInterceptor(),
	)))

	// Create gRPC server
	s.grpcServer = grpc.NewServer(opts...)

	// Register services
	generated.RegisterServiceServiceServer(s.grpcServer, s.serviceService)
	generated.RegisterInstanceServiceServer(s.grpcServer, s.instanceService)
	generated.RegisterLogServiceServer(s.grpcServer, s.logService)
	generated.RegisterExecServiceServer(s.grpcServer, s.execService)
	generated.RegisterPortForwardServiceServer(s.grpcServer, s.portForwardService)
	generated.RegisterHealthServiceServer(s.grpcServer, s.healthService)
	generated.RegisterSecretServiceServer(s.grpcServer, s.secretService)
	generated.RegisterConfigmapServiceServer(s.grpcServer, s.configService)
	generated.RegisterAuthServiceServer(s.grpcServer, s.authService)
	generated.RegisterAdminServiceServer(s.grpcServer, s.adminService)
	generated.RegisterNamespaceServiceServer(s.grpcServer, s.namespaceService)
	generated.RegisterAuditServiceServer(s.grpcServer, s.auditService)
	generated.RegisterStorageClassServiceServer(s.grpcServer, s.storageClassService)
	generated.RegisterVolumeServiceServer(s.grpcServer, s.volumeService)
	generated.RegisterSnapshotServiceServer(s.grpcServer, s.snapshotService)
	generated.RegisterDescribeServiceServer(s.grpcServer, s.describeService)
	generated.RegisterEventServiceServer(s.grpcServer, s.eventService)
	generated.RegisterReleaseServiceServer(s.grpcServer, s.releaseService)
	generated.RegisterObserveServiceServer(s.grpcServer, s.observeService)

	// Extra registrars (e.g. WatchService wired by runed for RUNE-028).
	for _, reg := range s.options.ExtraGRPCRegistrars {
		reg(s.grpcServer)
	}

	// Register reflection service for grpcurl/development
	reflection.Register(s.grpcServer)

	// Start server in a goroutine
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.logger.Info("Starting gRPC server", log.Str("address", addr), log.Bool("tls", s.options.EnableTLS))
		if err := s.grpcServer.Serve(lis); err != nil {
			s.logger.Error("gRPC server error", log.Err(err))
		}
	}()

	return nil
}

// authUnaryInterceptor enforces authentication for unary RPCs, with bootstrap exception
func (s *APIServer) authUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if !s.options.EnableAuth {
			return handler(ctx, req)
		}
		// Public / self-authenticating methods (version probe, bootstrap, and
		// the RUNE-201 refresh / enrollment-redeem RPCs that authenticate on
		// their own payload) bypass bearer auth. The set is defined once in
		// isPublicMethod so it can't drift from the rbac and transcoder gates.
		if isPublicMethod(info.FullMethod) {
			return handler(ctx, req)
		}
		// Otherwise, run normal auth
		ctx2, err := s.authFunc(ctx)
		if err != nil {
			return nil, err
		}
		return handler(ctx2, req)
	}
}

// authStreamInterceptor returns a stream interceptor for authentication.
func (s *APIServer) authStreamInterceptor() grpc.StreamServerInterceptor {
	return auth.StreamServerInterceptor(s.authFunc)
}

// rbac interceptors (policy-based)
func (s *APIServer) rbacUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if !s.options.EnableAuth {
			return handler(ctx, req)
		}

		// Same public / self-authenticating set as the auth interceptor — these
		// have no bearer subject to evaluate.
		if isPublicMethod(info.FullMethod) {
			return handler(ctx, req)
		}
		var ai *AuthInfo
		if v := ctx.Value(authCtxKey); v != nil {
			ai, _ = v.(*AuthInfo)
		}
		var subjectID string
		if ai != nil {
			subjectID = ai.SubjectID
		}
		if subjectID == "" {
			return nil, statusPermissionDenied("unauthorized, subjectID is empty")
		}
		resource, verb := methodToAction(info.FullMethod)
		ns := extractNamespace(req)
		allowed, err := s.evaluatePolicies(ctx, subjectID, resource, verb, ns)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "authorization error: %v", err)
		}
		if !allowed {
			return nil, deniedErr(ai, resource, verb, ns)
		}
		// Per-request additional RBAC requirements (RUNE-073): some writes
		// carry a privileged side-effect (e.g. flipping a StorageClass to
		// Default:true) that we gate behind a separate verb so operators
		// can grant a `readwrite` token without also granting the
		// privileged action.
		for _, extra := range extraRBACRequirements(info.FullMethod, req) {
			ok, err := s.evaluatePolicies(ctx, subjectID, extra.resource, extra.verb, ns)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "authorization error: %v", err)
			}
			if !ok {
				return nil, deniedErr(ai, extra.resource, extra.verb, ns)
			}
		}
		return handler(ctx, req)
	}
}

// rbacRequirement is a (resource, verb) tuple representing an additional
// RBAC check the request must pass. See extraRBACRequirements.
type rbacRequirement struct{ resource, verb string }

// extraRBACRequirements returns extra (resource, verb) pairs that the
// authenticated subject must also be authorised for, on top of the
// default verb derived from the method name. Used to gate privileged
// payload-shaped operations (e.g. setting a StorageClass Default:true)
// without inventing a separate gRPC method.
//
// Only rules whose ONLY entry point is an inbound RPC belong here.
// Anything a resource can also acquire in-process (cast/releasectl calls
// the orchestrator directly, where no interceptor runs) must live in
// pkg/authz and be enforced at the shared choke point instead. This hook
// cannot see those callers, so a rule placed here would cover one entry
// point and silently skip the other.
func extraRBACRequirements(fullMethod string, req interface{}) []rbacRequirement {
	switch fullMethod {
	case "/rune.api.StorageClassService/CreateStorageClass":
		if r, ok := req.(*generated.CreateStorageClassRequest); ok && r.GetStorageClass().GetDefault() {
			return []rbacRequirement{{resource: "storageclasses", verb: "set-default"}}
		}
	case "/rune.api.StorageClassService/UpdateStorageClass":
		if r, ok := req.(*generated.UpdateStorageClassRequest); ok && r.GetStorageClass().GetDefault() {
			return []rbacRequirement{{resource: "storageclasses", verb: "set-default"}}
		}
	}
	return nil
}

// admin interceptors (local-only)
func (s *APIServer) adminUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		// AdminBootstrap mints an auth-EXEMPT cluster-admin token (it is in
		// publicMethodSuffixes), so it is locked to a genuinely local caller
		// REGARDLESS of auth.allow_remote_admin, and fails CLOSED: if the peer
		// is absent (e.g. an in-process dashboard-transcoder call, where the
		// caller's locality can't be proven) or non-loopback, it is refused.
		// The only supported path is `rune admin bootstrap` run on the server.
		if strings.HasSuffix(info.FullMethod, "/rune.api.AdminService/AdminBootstrap") {
			if p, ok := peerFromContext(ctx); !ok || !isLocalhost(p) {
				return nil, statusPermissionDenied("bootstrap must be run locally on the server (run `rune admin bootstrap` on the host)")
			}
			return handler(ctx, req)
		}
		resource := methodToResource(info.FullMethod)
		if resource == "admin" && !s.allowRemoteAdmin {
			// If remote admin is allowed, skip the local admin check
			if p, ok := peerFromContext(ctx); ok {
				if !isLocalhost(p) {
					return nil, statusPermissionDenied("admin operations are allowed only from localhost unless auth.allow_remote_admin is true")
				}
			}

		}
		return handler(ctx, req)
	}
}

func (s *APIServer) rbacStreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if !s.options.EnableAuth {
			return handler(srv, ss)
		}
		var ai *AuthInfo
		if v := ss.Context().Value(authCtxKey); v != nil {
			ai, _ = v.(*AuthInfo)
		}
		var subjectID string
		if ai != nil {
			subjectID = ai.SubjectID
		}
		if subjectID == "" {
			return statusPermissionDenied("unauthorized")
		}
		resource, verb := methodToAction(info.FullMethod)
		check := func(namespace string) error {
			allowed, err := s.evaluatePolicies(ss.Context(), subjectID, resource, verb, namespace)
			if err != nil {
				return status.Errorf(codes.Internal, "authorization error: %v", err)
			}
			if !allowed {
				return deniedErr(ai, resource, verb, namespace)
			}
			return nil
		}
		if checksRequestNamespace(info.FullMethod) {
			return handler(srv, &namespaceCheckedStream{ServerStream: ss, check: check})
		}
		if err := check(""); err != nil {
			return err
		}
		return handler(srv, ss)
	}
}

// checksRequestNamespace says whether a right to one namespace is enough for a
// stream that names it. All other streams need a right to all namespaces.
func checksRequestNamespace(method string) bool {
	switch method {
	case generated.ServiceService_WatchServices_FullMethodName,
		generated.ServiceService_WatchScaling_FullMethodName:
		return true
	}
	return false
}

// namespaceCheckedStream checks the caller's right when a request arrives,
// since a stream's interceptor runs before there is one to read.
type namespaceCheckedStream struct {
	grpc.ServerStream
	check func(namespace string) error
}

func (s *namespaceCheckedStream) RecvMsg(m interface{}) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	var namespace *string
	switch req := m.(type) {
	case *generated.WatchServicesRequest:
		namespace = &req.Namespace
	case *generated.WatchScalingRequest:
		namespace = &req.Namespace
	default:
		return status.Errorf(codes.Internal, "authorization error: unexpected request %T", m)
	}
	// Set in the request, so that the handler reads the namespace checked here.
	*namespace = types.NS(*namespace)
	return s.check(*namespace)
}

// evaluatePolicies loads the subject's policies and checks if any rule allows
// the action. Delegates to the shared store-backed evaluator so the RBAC
// interceptor and the orchestrator's admission gate resolve verbs identically.
func (s *APIServer) evaluatePolicies(ctx context.Context, subjectID, resource, verb, namespace string) (bool, error) {
	return authz.NewStoreAuthorizer(s.store).Authorize(ctx, subjectID, resource, verb, namespace)
}

// SetReady forwards the startup-complete signal to the health service so
// GetServerVersion can report it. Upgrade verification keys on this, not on
// the version string alone: the control plane answers before the node
// phase runs.
func (s *APIServer) SetReady(v bool) {
	if s.healthService != nil {
		s.healthService.SetReady(v)
	}
}

// Stop stops the API server gracefully.
func (s *APIServer) Stop() error {
	s.stopOnce.Do(func() {
		s.stopErr = s.stop()
	})
	return s.stopErr
}

func (s *APIServer) stop() error {
	s.logger.Info("Stopping Rune Server")

	// Stop the alert evaluation loop before the stores go away.
	if s.alerter != nil && s.started {
		s.alerter.Stop()
	}

	// Stop the orchestrator first
	if s.orchestrator != nil {
		s.logger.Info("Stopping orchestrator")
		if err := s.orchestrator.Stop(); err != nil {
			s.logger.Error("Error stopping orchestrator", log.Err(err))
		}
	}

	// Ensure we only close the channel once
	select {
	case <-s.shutdownCh:
		// Channel is already closed, nothing to do
	default:
		close(s.shutdownCh)
	}

	// Stop the HTTP server FIRST. The dashboard /grpc transcoder dispatches
	// in-process into s.grpcServer via ServeHTTP, so the HTTP layer must
	// quiesce before the gRPC server is torn down — otherwise in-flight
	// transcoded requests hit a stopping gRPC server. Shutdown waits for
	// connections to drain; long-lived log/exec streams never go idle, so we
	// force a Close() once the grace window elapses (mirrors the gRPC path).
	if s.httpServer != nil {
		s.logger.Info("Stopping dashboard HTTP server")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := s.httpServer.Shutdown(ctx); err != nil {
			s.logger.Warn("dashboard HTTP graceful shutdown incomplete; forcing close", log.Err(err))
			_ = s.httpServer.Close()
		}
		cancel()
	}

	// Stop gRPC server (GracefulStop can block forever on open streams).
	if s.grpcServer != nil {
		s.logger.Info("Stopping gRPC server")
		stopped := make(chan struct{})
		go func() {
			s.grpcServer.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			s.logger.Warn("gRPC graceful stop timed out; forcing stop")
			s.grpcServer.Stop()
		}
	}

	// Wait for all goroutines to finish
	s.wg.Wait()
	s.logger.Info("Rune Server stopped")

	return nil
}

// logUnaryInterceptor returns a unary interceptor for logging.
func (s *APIServer) logUnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		start := time.Now()
		s.logger.Debug("gRPC request", log.Str("method", info.FullMethod))

		resp, err := handler(ctx, req)

		duration := time.Since(start)
		if err != nil {
			s.logger.Error("gRPC error",
				log.Str("method", info.FullMethod),
				log.Err(err),
				log.Duration("duration", duration))
		} else {
			s.logger.Debug("gRPC response",
				log.Str("method", info.FullMethod),
				log.Duration("duration", duration))
		}

		return resp, err
	}
}

// GetStore returns the store instance.
func (s *APIServer) GetStore() store.Store {
	return s.store
}

// GetObserveService returns the native observability service, or nil before
// Prepare. Used by runed to wire the agent forwarder's
// in-process ingest path (single-node) to LogStore.Write. Returns nil when
// observability is disabled is the caller's responsibility to check via
// ObserveService.Enabled.
func (s *APIServer) GetObserveService() *service.ObserveService {
	return s.observeService
}

// GetOrchestrator returns the orchestrator instance, or nil before Prepare.
// Used by runed as the log forwarder's source.
func (s *APIServer) GetOrchestrator() orchestrator.Orchestrator {
	return s.orchestrator
}

// logStreamInterceptor returns a stream interceptor for logging.
func (s *APIServer) logStreamInterceptor() grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		start := time.Now()
		s.logger.Debug("gRPC stream request", log.Str("method", info.FullMethod))

		err := handler(srv, ss)

		duration := time.Since(start)
		if err != nil {
			s.logger.Error("gRPC stream error",
				log.Str("method", info.FullMethod),
				log.Err(err),
				log.Duration("duration", duration))
		} else {
			s.logger.Debug("gRPC stream complete",
				log.Str("method", info.FullMethod),
				log.Duration("duration", duration))
		}

		return err
	}
}
