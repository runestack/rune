package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/runestack/rune/internal/config"
	"github.com/runestack/rune/pkg/api/client"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

type cmdOptions struct {
	namespace       string
	addressOverride string
	tokenOverride   string
	showLabels      bool
	noHeaders       bool
}

type resolvedResourceTarget struct {
	namespace  string
	targetType types.ResourceType
	target     string
}

// effectiveCmdNS returns effective namespace for the command, if not provided,
// the default namespace for the current context  else "" is returned
func effectiveCmdNS(namespace string) string {
	// Set Namespace
	if namespace != "" {
		return namespace
	}

	defaultNamespace := viper.GetString("contexts.default.defaultNamespace")
	if defaultNamespace != "" {
		return defaultNamespace
	}

	return ""
}

func parseTargetExpression(targetExpression string) types.ResourceType {
	if strings.Contains(targetExpression, "instance/") || strings.Contains(targetExpression, "inst/") {
		return types.ResourceTypeInstance
	}

	if strings.Contains(targetExpression, "service/") || strings.Contains(targetExpression, "svc/") {
		return types.ResourceTypeService
	}

	return ""
}

func resolveResourceTarget(apiClient *client.Client, targetExpression string, namespace string) (*resolvedResourceTarget, error) {

	targetType := parseTargetExpression(targetExpression)

	switch targetType {
	case types.ResourceTypeInstance:
		return resolveTargetInstance(apiClient, targetExpression, namespace)
	case types.ResourceTypeService:
		return resolveTargetService(apiClient, targetExpression, namespace)
	}

	// try to resolve as a service
	serviceTarget, err := resolveTargetService(apiClient, targetExpression, namespace)
	if err == nil {
		return serviceTarget, nil
	}

	// try to resolve as an instance if it's not a service
	instanceTarget, err := resolveTargetInstance(apiClient, targetExpression, namespace)
	if err == nil {
		return instanceTarget, nil
	}

	// Neither matched. Give an actionable error that tells the user what
	// the resolver actually tried, instead of leaking the cryptic "instance
	// not found" message from the LAST attempt (which made it look like
	// the user typed an instance ID when they typed a service name).
	return nil, fmt.Errorf("no service or instance named %q in namespace %q\n"+
		"  · `rune get services -n %s` to list services\n"+
		"  · `rune get instances -n %s --show-failed` to list instances (including Failed tombstones)",
		targetExpression, namespace, namespace, namespace)
}

func resolveTargetService(apiClient *client.Client, target string, namespace string) (*resolvedResourceTarget, error) {

	serviceClient := client.NewServiceClient(apiClient)
	_, err := serviceClient.GetService(namespace, target)
	if err != nil {
		return nil, err
	}

	return &resolvedResourceTarget{targetType: types.ResourceTypeService, target: target, namespace: namespace}, nil
}

func resolveTargetInstance(apiClient *client.Client, target string, namespace string) (*resolvedResourceTarget, error) {
	instanceClient := client.NewInstanceClient(apiClient)

	// First try literal lookup — fast path when the user pasted a UUID
	// from `rune get instances`. The server's GetInstance only looks up
	// by ID, not by name.
	if _, err := instanceClient.GetInstance(namespace, target); err == nil {
		return &resolvedResourceTarget{targetType: types.ResourceTypeInstance, target: target, namespace: namespace}, nil
	}

	// Fallback: match by NAME, then by unique short (hex-prefix) id — the
	// human-readable name and the abbreviated 8-hex id that
	// `rune get instances` prints. Name matching prefers the live record over
	// a Failed tombstone. Adding the short-id leg here is what makes
	// `rune exec <short-id>` / `rune port-forward <short-id>` work; before,
	// only `rune logs` resolved them (server-side).
	inst, err := resolveInstanceByNameOrIDPrefix(instanceClient, namespace, target)
	if err != nil {
		// Ambiguous prefixes carry an actionable message; surface those.
		// Anything else collapses to the resolver's standard miss so the
		// caller can try other resource kinds.
		if strings.Contains(err.Error(), "ambiguous") {
			return nil, err
		}
		return nil, fmt.Errorf("instance not found by id or name: %s", target)
	}
	return &resolvedResourceTarget{targetType: types.ResourceTypeInstance, target: inst.ID, namespace: namespace}, nil
}

// resolveInstanceByNameOrIDPrefix finds an instance by NAME or by a unique
// short (hex-prefix) id within a namespace. Used where the server's
// GetInstance — which accepts only a full UUID — has already missed, so
// `rune get instance <name|short-id>` accepts the same targets as
// `rune exec` / `rune logs`. Name matching prefers the live record over a
// Failed tombstone, mirroring the target resolver.
func resolveInstanceByNameOrIDPrefix(instanceClient *client.InstanceClient, namespace, target string) (*types.Instance, error) {
	insts, err := instanceClient.ListInstances(namespace, "", "", "")
	if err != nil {
		return nil, fmt.Errorf("failed to get instance %q: %w", target, err)
	}

	var live, newestFailed *types.Instance
	for _, inst := range insts {
		if inst.Name != target {
			continue
		}
		switch {
		case inst.Status != types.InstanceStatusFailed && inst.Status != types.InstanceStatusDeleted:
			live = inst
		case inst.Status == types.InstanceStatusFailed && inst.FailedAt != nil:
			if newestFailed == nil || inst.FailedAt.After(*newestFailed.FailedAt) {
				newestFailed = inst
			}
		}
	}
	if live != nil {
		return live, nil
	}
	if newestFailed != nil {
		return newestFailed, nil
	}

	match, err := matchInstanceByIDPrefix(insts, target, namespace)
	if err != nil {
		return nil, err
	}
	if match != nil {
		return match, nil
	}
	return nil, fmt.Errorf("no instance named %q in namespace %q", target, namespace)
}

// matchInstanceByIDPrefix resolves a git/docker style short instance id against
// an already-fetched instance list. Returns (nil, nil) when the target isn't a
// plausible hex prefix or nothing matches, so callers can continue their own
// fallback chain; returns an error only for an ambiguous prefix, which must
// never silently resolve to one of several candidates.
func matchInstanceByIDPrefix(insts []*types.Instance, target, namespace string) (*types.Instance, error) {
	if !utils.IsHexIDPrefix(target) {
		return nil, nil
	}
	var matches []*types.Instance
	for _, inst := range insts {
		if strings.HasPrefix(inst.ID, target) {
			matches = append(matches, inst)
		}
	}
	switch len(matches) {
	case 0:
		return nil, nil
	case 1:
		return matches[0], nil
	default:
		return nil, fmt.Errorf("instance id prefix %q is ambiguous: %d instances match in namespace %s", target, len(matches), namespace)
	}
}

// buildClientOptions builds ClientOptions using current context from viper and an optional address override.
func buildClientOptions(addressOverride string) *client.ClientOptions {
	opts := client.DefaultClientOptions()
	// Address precedence: explicit override > context server (normalized) > default
	rawTarget := addressOverride
	if rawTarget == "" {
		rawTarget = viper.GetString("contexts.default.server")
	}
	if rawTarget != "" {
		opts.Address = ensureDefaultGRPCPort(rawTarget)
	}
	// Token from context/env
	if t := viper.GetString("contexts.default.token"); t != "" {
		opts.Token = t
	} else if t, ok := getEnv("RUNE_TOKEN"); ok {
		opts.Token = t
	}
	// Refresh grant (RUNE-201): enables transparent access-token renewal. The
	// OnRefresh callback persists rotated tokens back to the current context.
	if rt := viper.GetString("contexts.default.refreshToken"); rt != "" {
		opts.RefreshToken = rt
	} else if rt, ok := getEnv("RUNE_REFRESH_TOKEN"); ok {
		opts.RefreshToken = rt
	}
	if opts.RefreshToken != "" {
		opts.OnRefresh = func(accessToken, refreshToken string, _ int64) error {
			return persistRefreshedTokens(accessToken, refreshToken)
		}
	}
	applyTLSOptions(opts, rawTarget)
	return opts
}

// applyTLSOptions threads the current context's TLS transport settings onto
// opts for the given raw target (an --api-server override, else the context's
// server). A grpcs:// scheme on the target turns TLS on. The context's pin and
// CA file are applied only when the target IS the context's own server: a pin
// is bound to one server, so a --server override to a different host must not
// reuse it (and context.tls is likewise that server's). The plaintext warning
// is deferred to warnIfPlaintextCredential, run after any --token override.
func applyTLSOptions(opts *client.ClientOptions, rawTarget string) {
	opts.UseTLS, opts.TLSPinSHA256, opts.TLSCertFile = tlsDecision(rawTarget,
		viper.GetString("contexts.default.server"),
		contextTLSFlag(),
		viper.GetString("contexts.default.caFingerprint"),
		viper.GetString("contexts.default.caFile"),
		true)
}

// tlsDecision resolves the transport TLS settings for dialing rawTarget given
// a context's stored server/tls/pin/caFile. A grpcs:// scheme on the target
// turns TLS on. The context's tls/pin/CA apply only when the target IS that
// context's own server — a pin is bound to one host, so a different target is
// never dialed with it. Shared by the ambient-context path (applyTLSOptions)
// and login's per-target-context dials.
// allowLoopbackPlaintext must be false for the login path: a login dials, then
// stores the target as the context, so a plaintext dial there would persist a
// `tls: true` context pointing at an address it can only reach in clear, and
// every later command fails. Login therefore always dials a TLS-asking context
// over TLS. The loopback carve-out is for
// ordinary dials only, where a local plaintext tunnel is dialed, not stored.
func tlsDecision(rawTarget, ctxServer string, ctxTLS bool, ctxPin, ctxCAFile string, allowLoopbackPlaintext bool) (useTLS bool, pin, caFile string) {
	same := sameServerAddr(rawTarget, ctxServer)
	// The context "asks for TLS" through any of its signals, whichever source it
	// came from: an explicit tls:, a stored grpcs:///https:// server (older `login`
	// encoded TLS only in the scheme), or a pin/CA — a pin/CA is meaningless over
	// plaintext and the client reads it only under TLS.
	ctxAsksTLS := ctxTLS || schemeIsTLS(ctxServer) || ctxPin != "" || ctxCAFile != ""
	// The context's TLS applies to its own server; a grpcs://
	// target turns TLS on for any host. A pin/CA is applied only to that same
	// server, since a pin is bound to one host and never travels to an override.
	base := (same && ctxAsksTLS) || schemeIsTLS(rawTarget)
	if same {
		pin, caFile = ctxPin, ctxCAFile
	}
	// A context that asks for TLS is never dialed in plaintext, whatever the
	// address form — including an --api-server override to a different host.
	useTLS = base
	if ctxAsksTLS {
		useTLS = true
	}
	// One exception, for ordinary dials only, and it only holds back that new
	// forcing: an explicit plaintext scheme (grpc://, http://) to loopback stays
	// plaintext so a local tunnel keeps working. Gated on !base, so a target
	// already dialed over TLS stays TLS — the exception never turns TLS into plaintext.
	if allowLoopbackPlaintext && !base && schemeIsPlaintext(rawTarget) && isLoopbackAddress(ensureDefaultGRPCPort(rawTarget)) {
		useTLS = false
	}
	return useTLS, pin, caFile
}

// schemeIsPlaintext reports whether a server value carries an explicit plaintext
// scheme (grpc:// or http://), matched case-insensitively. A bare host:port has
// no scheme and is not "explicit".
func schemeIsPlaintext(server string) bool {
	if u, err := url.Parse(server); err == nil {
		switch strings.ToLower(u.Scheme) {
		case "grpc", "http":
			return true
		}
	}
	return false
}

// loginDialOptions builds the dial options for a login target, using the
// target context's TLS (not the ambient one). tlsDecision handles the
// same-server case (including a stored grpcs:// and a pin/CA implying TLS).
// When the target host differs from the stored server the pin no longer
// applies, but any TLS signal on the old context — explicit tls, a pin/CA that
// implied it, or a grpcs:// stored server — means the new server is almost
// certainly TLS too, so TLS is forced on (unpinned) rather than sending the
// verify RPC in clear. tok is the bearer ("" for the no-auth enroll/refresh
// dials).
func loginDialOptions(server string, tctx Context, tok string) *client.ClientOptions {
	o := client.DefaultClientOptions()
	o.Address = ensureDefaultGRPCPort(server)
	o.Token = tok
	o.DialTimeout = loginDialTimeout
	// tlsDecision now forces TLS whenever the target context asks for it — by
	// explicit tls, a pin/CA, or a grpcs:// server — for any address, so a login
	// to a changed host is never sent in clear. No separate server-changed force
	// is needed.
	o.UseTLS, o.TLSPinSHA256, o.TLSCertFile = tlsDecision(server, tctx.Server, tctx.TLS, tctx.CAFingerprint, tctx.CAFile, false)
	return o
}

// schemeIsTLS reports whether a server value carries a TLS scheme (grpcs:// or
// https://), matched case-insensitively. A bare host:port has no scheme.
func schemeIsTLS(server string) bool {
	if u, err := url.Parse(server); err == nil {
		switch strings.ToLower(u.Scheme) {
		case "grpcs", "https":
			return true
		}
	}
	return false
}

// sameServerAddr reports whether two server addresses denote the same gRPC
// endpoint, comparing normalized host:port case-insensitively (so a scheme,
// a missing default port or letter case don't cause a false mismatch).
func sameServerAddr(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(ensureDefaultGRPCPort(a), ensureDefaultGRPCPort(b))
}

// clearPinOnServerChange wipes a context's pinned certificate (SPKI
// fingerprint and CA file) when newServer denotes a different host than the
// context's stored server: the pin was bound to the old host, so carrying it
// over would pin the wrong server or refuse the new one on handshake. tls is
// left on — a TLS context implies the new server is TLS too; the operator
// re-pins with `rune context trust`. Shared by `login` and `context set`.
func clearPinOnServerChange(ctx Context, newServer, contextName string) Context {
	if ctx.Server != "" && !sameServerAddr(newServer, ctx.Server) && (ctx.CAFingerprint != "" || ctx.CAFile != "") {
		ctx.CAFingerprint = ""
		ctx.CAFile = ""
		// The pin was this context's only TLS signal, so keep TLS on (now
		// unpinned) rather than silently dropping to plaintext on the new
		// server. The operator re-pins with `rune context trust`.
		ctx.TLS = true
		fmt.Fprintf(os.Stderr,
			"note: server changed; cleared the pinned certificate but kept TLS on — run `rune context trust %s` to pin the new server\n",
			contextName)
	}
	return ctx
}

// resolveSavedServer computes the host:port and tls to store for a --server
// value. A TLS scheme (grpcs://, https://) is stripped to the bare host:port
// and recorded as an explicit tls: true, so the stored context carries the
// intent in a field rather than a scheme buried in the server value. A stored
// TLS scheme carries TLS over even when the host changes: a scheme-only TLS
// signal must survive a server change just as an explicit tls: true does, or a
// legacy grpcs:// context would drop to plaintext on the first `context set` /
// `login` that moves it. Shared by `login` and `context set`.
func resolveSavedServer(oldServer, newServer string) (addr string, tls bool) {
	addr = ensureDefaultGRPCPort(newServer)
	// Store tls: true when either the new value or the previously stored server
	// carries a TLS scheme. Never returns false for an explicit tls (callers
	// only ever set, never clear, from this).
	tls = schemeIsTLS(newServer) || schemeIsTLS(oldServer)
	return addr, tls
}

// warnPlaintextCredential warns when a credential would cross a non-loopback
// link in clear with TLS off, unless insecurePlaintext is set. It names the
// context the caller is acting on (not necessarily the ambient one — login may
// target a different context) and writes to w. Warn-only for now; a later
// release refuses.
func warnPlaintextCredential(w io.Writer, opts *client.ClientOptions, insecurePlaintext bool, contextName string) {
	if opts.UseTLS || insecurePlaintext {
		return
	}
	if hasCredential(opts) && !isLoopbackAddress(opts.Address) {
		if contextName == "" {
			contextName = "default"
		}
		fmt.Fprintf(w,
			"warning: sending credentials over plaintext gRPC to %s; enable TLS with `rune context trust %s`, "+
				"or set insecurePlaintext on the context to silence this.\n",
			opts.Address, contextName)
	}
}

// warnIfPlaintextCredential is the ambient-context wrapper: the credential and
// posture both come from the current context mirrored into viper.
func warnIfPlaintextCredential(opts *client.ClientOptions) {
	warnPlaintextCredential(os.Stderr, opts, viper.GetBool("contexts.default.insecurePlaintext"), viper.GetString("current-context"))
}

func hasCredential(o *client.ClientOptions) bool { return o.Token != "" || o.RefreshToken != "" }

// shouldWarnPlaintextSecret reports whether a no-bearer enroll/refresh dial
// would send the code/grant (secrets in the RPC body) in clear over a
// non-loopback link, honouring the target context's insecurePlaintext opt-out.
func shouldWarnPlaintextSecret(o *client.ClientOptions, insecurePlaintext bool) bool {
	return !o.UseTLS && !insecurePlaintext && !isLoopbackAddress(o.Address)
}

// loginDialTimeout bounds a login dial. It is a var only so command tests can
// shorten it and not block on an unreachable address.
var loginDialTimeout = 30 * time.Second

// loginDial preflights a no-pin TLS handshake so an untrusted server
// certificate reports in a second (gRPC would otherwise retry the handshake
// until its 30s dial deadline), then opens the gRPC client. The pin path
// verifies by SPKI rather than chain, so it skips the preflight.
func loginDial(o *client.ClientOptions) (*client.Client, error) {
	if o.UseTLS && o.TLSPinSHA256 == "" {
		// Only a definitive certificate problem is fatal here — surface it fast
		// with a trust/mismatch hint. Any other preflight failure (an
		// HTTPS_PROXY-only reachable server, a dns:/// target tls.Dial can't
		// parse, a handshake slower than the preflight budget) is not
		// conclusive: fall through to the real, proxy-aware gRPC dial, which is
		// the single source of truth for reachability.
		if err := client.PreflightServerCert(o.Address, o.TLSCertFile, 5*time.Second); err != nil {
			if client.IsCertUntrusted(err) || client.IsCertHostnameMismatch(err) {
				return nil, err
			}
		}
	}
	return client.NewClient(o)
}

// loginConnectError turns a login dial failure into an actionable message.
// The advice depends on why the certificate was rejected and how the user
// authenticated, so that every command it prints actually runs:
//   - a hostname mismatch is not a trust problem (don't suggest pinning);
//   - with a caFile, the operator chose a CA, so point at the CA/host, not TOFU;
//   - otherwise it is TOFU: the verify path can re-run with --no-verify and
//     then pin, but an enroll/refresh dial can't be skipped (it mints the
//     token), so those must create and pin the context first.
//
// credFlags reproduces the credential flag the user passed (a secret token
// shown as a placeholder) so the suggested verify command is runnable.
func loginConnectError(server, contextName, credFlags string, enrollOrRefresh, caFileSet bool, err error) error {
	switch {
	case client.IsCertHostnameMismatch(err):
		return fmt.Errorf("server certificate for %s is valid for a different name; you are likely reaching the wrong host (check DNS) — this is not a trust problem, so do not pin it: %w",
			server, err)
	case client.IsCertUntrusted(err) && caFileSet:
		return fmt.Errorf("server certificate for %s is not signed by the CA in the context's caFile; check the CA and that you are reaching the right host: %w",
			server, err)
	case client.IsCertUntrusted(err) && enrollOrRefresh:
		// The enroll/refresh exchange mints the token, so it can't be skipped
		// with --no-verify; the context has to exist and be pinned first. It
		// has no token yet, so the printed `context set` carries a literal
		// throwaway: it's overwritten when the enroll/refresh login re-runs,
		// and — since the context is plaintext until `trust` pins it — a real
		// refresh grant pasted here would sit in the config as a bearer. Hence
		// a harmless placeholder, not <token>.
		return fmt.Errorf("server certificate for %s isn't trusted, and the enrollment/refresh exchange can't be skipped, so create and pin the context first, then re-run it. "+
			"Use the literal placeholder token below — it's replaced when you re-run with --enroll/--refresh; do not paste your real refresh grant, as the context is plaintext until trust pins it:\n"+
			"  rune context set %s --server %s --token placeholder\n"+
			"  rune context trust %s\n"+
			"then re-run your enroll/refresh login: %w",
			server, contextName, server, contextName, err)
	case client.IsCertUntrusted(err):
		return fmt.Errorf("server certificate for %s isn't trusted: run `rune login %s --server %s %s --no-verify`, "+
			"then `rune context trust %s` to pin it (or pass a CA you trust): %w",
			server, contextName, server, credFlags, contextName, err)
	default:
		// Don't suggest grpc:// here: login forces TLS for a context that asks
		// for it, including to loopback, and ignores a grpc:// scheme — so the
		// hint would only send the operator in a circle. The grpc:// way out is
		// named on an ordinary dial (dialWithLoopbackHint), which honours it.
		return fmt.Errorf("failed to connect to server %s: %w", server, err)
	}
}

// bootstrapConnectError augments a failed admin-bootstrap connection with the
// same kind of trust hint `rune login` gives. With no context configured the
// command dials the localhost default in plaintext, which times out against a
// TLS-only server and reports nothing actionable. If no context is set and the
// server turns out to speak TLS, print the context set/trust steps; otherwise
// return the original error unchanged. Called only on the error path, so the
// extra TLS probe costs nothing in the normal case.
func bootstrapConnectError(err error) error {
	target := getTargetRuneServer()
	useTLS, _, _ := tlsDecision(target,
		viper.GetString("contexts.default.server"),
		contextTLSFlag(),
		viper.GetString("contexts.default.caFingerprint"),
		viper.GetString("contexts.default.caFile"),
		true)
	if useTLS {
		// The dial already used TLS; a cert or hostname failure is carried in err
		// and belongs to the login-style hints, not this one.
		return err
	}
	if _, ferr := fetchServerFingerprint(target); ferr != nil {
		return err
	}
	return bootstrapTrustHint(target, currentContextName(), err)
}

// currentContextName returns the configured current context's name, or "" when
// none is set, so a hint can trust the existing context instead of inventing a
// second one.
func currentContextName() string {
	cfg, err := loadContextConfig()
	if err != nil || cfg == nil || cfg.CurrentContext == "" {
		return ""
	}
	if _, ok := cfg.Contexts[cfg.CurrentContext]; !ok {
		return ""
	}
	return cfg.CurrentContext
}

// bootstrapTrustHint builds the "server speaks TLS but we dialed plaintext"
// message. If a context already exists it only needs trusting (naming it);
// with none, suggest creating one — `admin`, matching the docs — first.
func bootstrapTrustHint(target, contextName string, err error) error {
	if contextName != "" {
		return fmt.Errorf("%s is serving TLS, but context %q dials it in plaintext. Trust its certificate, then re-run:\n"+
			"  rune context trust %s\n"+
			"  rune admin bootstrap …: %w", target, contextName, contextName, err)
	}
	return fmt.Errorf("%s is serving TLS, but no context is set, so this dialed it in plaintext. Set up and pin a context, then re-run:\n"+
		"  rune context set admin --server %s --token none\n"+
		"  rune context trust admin\n"+
		"  rune admin bootstrap …: %w", target, target, err)
}

// contextAsksTLS reports whether the current context (mirrored into viper) asks
// for TLS by any signal: an explicit tls, a grpcs:///https:// server, or a pin/CA.
func contextAsksTLS() bool {
	return contextTLSFlag() ||
		schemeIsTLS(viper.GetString("contexts.default.server")) ||
		viper.GetString("contexts.default.caFingerprint") != "" ||
		viper.GetString("contexts.default.caFile") != ""
}

// contextTLSFlag reports whether the context's tls value means TLS. It starts
// from viper.GetBool and only ever adds to it, so it can never read as off a
// value GetBool already covers: bool true, "true"/"t"/"1",
// and an integer like `tls: 1`. On top of that it accepts YAML's yes/on/y,
// which GetBool (via its strconv parse) treats as false — on the
// no-current-context path that read decides the dial, so a TLS context must not
// fall through to a plaintext one.
func contextTLSFlag() bool {
	const key = "contexts.default.tls"
	if viper.GetBool(key) {
		return true
	}
	if s, ok := viper.Get(key).(string); ok {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "yes", "on", "y":
			return true
		}
	}
	return false
}

// shellSingleQuote wraps s so it pastes into a POSIX shell as a single
// argument, whatever spaces or metacharacters a path holds. An embedded single
// quote is closed, backslash-escaped, then reopened. Used for the path in a
// hint the user is meant to copy and run.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// isLoopbackAddress reports whether addr (host:port) targets loopback.
func isLoopbackAddress(addr string) bool {
	host := addr
	if h, _, err := netSplitHostPortSafe(addr); err == nil {
		host = h
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[") // bare "[::1]"
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// newAPIClient creates a new client using buildClientOptions with optional address and token overrides.
func newAPIClient(addressOverride string, tokenOverride string) (*client.Client, error) {
	opts := buildClientOptions(addressOverride)
	if tokenOverride != "" {
		opts.Token = tokenOverride
	}
	warnIfPlaintextCredential(opts)
	return dialWithLoopbackHint(opts)
}

// dialWithLoopbackHint opens the client and, when a TLS dial to loopback fails,
// names the grpc:// way out — a TLS context now forces TLS even to loopback, so a
// local plaintext tunnel would otherwise fail opaquely.
func dialWithLoopbackHint(opts *client.ClientOptions) (*client.Client, error) {
	c, err := client.NewClient(opts)
	if err != nil && opts.UseTLS && isLoopbackAddress(opts.Address) {
		return nil, fmt.Errorf("%w (if %s is a local plaintext tunnel, dial it as grpc://%s)", err, opts.Address, opts.Address)
	}
	return c, err
}

// newDefaultClient creates a new client using buildClientOptions with optional address and token overrides.
func createAPIClient(opts *cmdOptions) (*client.Client, error) {
	clientOpts := buildClientOptions(opts.addressOverride)
	if opts.tokenOverride != "" {
		clientOpts.Token = opts.tokenOverride
	}
	warnIfPlaintextCredential(clientOpts)
	return dialWithLoopbackHint(clientOpts)
}

// resolveResourceType resolves a resource type from user input to a canonical type
func resolveResourceType(input string) (string, error) {
	// Lookup the resource type alias
	if resourceType, ok := resourceAliases[input]; ok {
		return resourceType, nil
	}

	return "", fmt.Errorf("unsupported resource type: %s", input)
}

// ensureDefaultGRPCPort ensures a server address includes a port, defaulting to types.DefaultGRPCPort for gRPC.
// Accepts either a bare host or an http/https URL; returns host:port without scheme.
// Examples:
//   - https://prod.example.com -> prod.example.com:7863
//   - example.com -> example.com:7863
//   - host:9000 -> host:9000 (unchanged)
func ensureDefaultGRPCPort(server string) string {
	if server == "" {
		return server
	}
	host := server
	if u, err := url.Parse(server); err == nil && u.Host != "" {
		host = u.Host
	}
	if _, _, err := netSplitHostPortSafe(host); err == nil {
		return host
	}
	// A bracketed IPv6 literal with no port, e.g. "[::1]".
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return fmt.Sprintf("%s:%d", host, config.DefaultGRPCPort)
	}
	if !strings.Contains(host, ":") {
		return fmt.Sprintf("%s:%d", host, config.DefaultGRPCPort)
	}
	return host
}

func getTargetRuneServer() string {
	// Determine target display name
	var targetDisplay string
	if s := viper.GetString("contexts.default.server"); s != "" {
		targetDisplay = ensureDefaultGRPCPort(s)
	} else {
		return fmt.Sprintf("localhost:%d", config.DefaultGRPCPort)
	}
	return targetDisplay
}

// outputResource outputs a resource in the specified format
func outputResource(resources interface{}, opts *getOptions) error {
	switch opts.outputFormat {
	case "json":
		return outputJSON(resources)
	case "yaml":
		return outputYAML(resources)
	case "table", "":
		return outputTable(resources, opts)
	default:
		return fmt.Errorf("unsupported output format: %s", opts.outputFormat)
	}
}

// outputTable outputs resources in table format
func outputTable(resources interface{}, opts *getOptions) error {
	switch r := resources.(type) {
	case []*types.Service:
		return outputServicesTable(r, opts)
	case []*types.Instance:
		return outputInstancesTable(r, opts)
	case []*types.Namespace:
		return outputNamespacesTable(r, opts)
	case []*types.Secret:
		return outputSecretsTable(r, opts)
	case []*types.Configmap:
		return outputConfigmapsTable(r, opts)
	case []*generated.DeletionOperation:
		return outputDeletionOperationsTable(r, opts)
	// TODO: Add more resource types here
	default:
		return fmt.Errorf("unsupported resource type for table output")
	}
}

// outputJSON outputs resources in JSON format
func outputJSON(resources interface{}) error {
	jsonData, err := json.MarshalIndent(resources, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal resources to JSON: %w", err)
	}
	fmt.Println(string(jsonData))
	return nil
}

// outputYAML outputs resources in YAML format
func outputYAML(resources interface{}) error {
	yamlData, err := yaml.Marshal(resources)
	if err != nil {
		return fmt.Errorf("failed to marshal resources to YAML: %w", err)
	}
	fmt.Println(string(yamlData))
	return nil
}

// netSplitHostPortSafe tries to split host:port but tolerates missing port
func netSplitHostPortSafe(hostport string) (host, port string, err error) {
	if strings.HasPrefix(hostport, "[") {
		// IPv6 literal
		if i := strings.LastIndex(hostport, "]"); i != -1 {
			host = hostport[:i+1]
			rest := hostport[i+1:]
			if strings.HasPrefix(rest, ":") {
				port = rest[1:]
				if port == "" {
					return "", "", fmt.Errorf("missing port")
				}
				return host, port, nil
			}
			return host, "", fmt.Errorf("no port")
		}
	}
	if i := strings.LastIndex(hostport, ":"); i != -1 && !strings.Contains(hostport[i+1:], ":") {
		return hostport[:i], hostport[i+1:], nil
	}
	return "", "", fmt.Errorf("no port")
}

// formatAge formats a time.Time as a human-readable age string
func formatAge(t time.Time) string {
	if t.IsZero() {
		return "Unknown"
	}

	duration := time.Since(t)
	if duration < time.Minute {
		return "Just now"
	} else if duration < time.Hour {
		minutes := int(duration.Minutes())
		return fmt.Sprintf("%dm", minutes)
	} else if duration < 24*time.Hour {
		hours := int(duration.Hours())
		return fmt.Sprintf("%dh", hours)
	} else if duration < 30*24*time.Hour {
		days := int(duration.Hours() / 24)
		return fmt.Sprintf("%dd", days)
	} else if duration < 365*24*time.Hour {
		months := int(duration.Hours() / 24 / 30)
		return fmt.Sprintf("%dmo", months)
	}
	years := int(duration.Hours() / 24 / 365)
	return fmt.Sprintf("%dy", years)
}

// readLine reads up to and including the next newline, and nothing after it:
// the rest of stdin can be for someone else, such as a script that bash reads
// from the same input.
func readLine(in io.Reader) (string, error) {
	var line strings.Builder
	b := make([]byte, 1)
	for {
		n, err := in.Read(b)
		if n > 0 {
			line.WriteByte(b[0])
			if b[0] == '\n' {
				return line.String(), nil
			}
		}
		if err != nil {
			return line.String(), err
		}
	}
}
