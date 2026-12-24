package service

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/runner/docker/registryauth"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/runestack/rune/pkg/utils"
	"github.com/spf13/viper"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// NetworkStatusProvider is the minimal surface AdminService needs to
// answer NetworkStatus RPCs. The vip allocator implements it. The
// indirection keeps AdminService independent of the networking
// package so existing admin tests don't grow a transitive dep.
type NetworkStatusProvider interface {
	Status() (cn types.ClusterNetwork, pendingReleases int)
}

// AdminService implements generated.AdminServiceServer
type AdminService struct {
	generated.UnimplementedAdminServiceServer
	st       store.Store
	logger   log.Logger
	netSP    NetworkStatusProvider
	upgrader UpgradeStager
	// registryMu serializes every registry RPC. They all read-modify-write the
	// one global viper config (UnmarshalKey → edit → Set → WriteConfig), so
	// without it two concurrent adds each start from the same snapshot and the
	// last writer drops the other's entry, and a read racing a write trips
	// "concurrent map read and map write" on viper's maps.
	registryMu sync.Mutex
}

func NewAdminService(st store.Store, logger log.Logger) *AdminService {
	if logger == nil {
		logger = log.GetDefaultLogger().WithComponent("admin-service")
	} else {
		logger = logger.WithComponent("admin-service")
	}
	return &AdminService{st: st, logger: logger}
}

// SetNetworkStatusProvider plugs in the live VIP allocator. Calling
// NetworkStatus before this is invoked returns codes.Unavailable.
func (s *AdminService) SetNetworkStatusProvider(p NetworkStatusProvider) {
	s.netSP = p
}

// AdminBootstrap creates the built-in root subject and returns a management token (opaque secret once)
func (s *AdminService) AdminBootstrap(ctx context.Context, _ *generated.AdminBootstrapRequest) (*generated.AdminBootstrapResponse, error) {
	ur := repos.NewUserRepo(s.st)
	tr := repos.NewTokenRepo(s.st)

	root, err := ur.GetByName(ctx, "root")
	switch {
	case store.IsNotFoundError(err):
		// Genuine first run — root does not exist yet; created below.
	case err != nil:
		return nil, err
	default:
		// Root already exists. AdminBootstrap is a PUBLIC, unauthenticated
		// endpoint (publicMethodSuffixes) that mints a cluster-admin token, so
		// it MUST only work on genuine first run — otherwise anyone who can
		// reach the API could re-bootstrap and escalate to root on an
		// already-configured cluster. Refuse if root already holds an active
		// token. (A first run that created root but failed before issuing a
		// token leaves no active token, so it stays recoverable.)
		toks, terr := tr.List(ctx)
		if terr != nil {
			return nil, terr
		}
		for i := range toks {
			if toks[i].SubjectID == root.ID && !toks[i].Revoked {
				return nil, status.Error(codes.FailedPrecondition,
					"cluster already bootstrapped: a cluster admin already exists")
			}
		}
	}

	// Ensure root user exists; create if missing (first run).
	if root == nil {
		createdRoot, err := ur.Create(ctx, &types.User{Name: "root"})
		if err != nil {
			return nil, err
		}
		root = createdRoot
	}

	// Ensure root policy attached to root user
	if err := s.ensureUserHasPolicy(ctx, ur, root, "root"); err != nil {
		return nil, err
	}
	// Issue root token with unique name
	name := fmt.Sprintf("bootstrap-admin-%d", time.Now().UnixNano())
	tok, secret, err := tr.IssueStatic(ctx, name, root.ID, "user", "bootstrap-admin", 0)
	if err != nil {
		return nil, err
	}
	return &generated.AdminBootstrapResponse{TokenId: tok.ID, TokenSecret: secret, SubjectId: root.ID}, nil
}

// ensureUserHasPolicy attaches policyName to user if missing
func (s *AdminService) ensureUserHasPolicy(ctx context.Context, ur *repos.UserRepo, u *types.User, policyName string) error {
	for _, p := range u.Policies {
		if p == policyName {
			return nil
		}
	}
	u.Policies = append(u.Policies, policyName)
	return ur.Update(ctx, u)
}

// PolicyCreate creates or updates a policy
func (s *AdminService) PolicyCreate(ctx context.Context, req *generated.PolicyCreateRequest) (*generated.PolicyCreateResponse, error) {
	pr := repos.NewPolicyRepo(s.st)
	p := &types.Policy{Name: req.Policy.Name, Description: req.Policy.Description, Builtin: false}
	for _, r := range req.Policy.Rules {
		p.Rules = append(p.Rules, types.PolicyRule{Resource: r.Resource, Verbs: r.Verbs, Namespace: r.Namespace})
	}
	if err := pr.Create(ctx, p); err != nil {
		// try update if exists
		if err := pr.Update(ctx, p); err != nil {
			return nil, err
		}
	}
	return &generated.PolicyCreateResponse{Policy: req.Policy}, nil
}

// PolicyUpdate updates a policy
func (s *AdminService) PolicyUpdate(ctx context.Context, req *generated.PolicyUpdateRequest) (*generated.PolicyUpdateResponse, error) {
	pr := repos.NewPolicyRepo(s.st)
	p := &types.Policy{Name: req.Policy.Name, Description: req.Policy.Description, Builtin: req.Policy.Builtin}
	for _, r := range req.Policy.Rules {
		p.Rules = append(p.Rules, types.PolicyRule{Resource: r.Resource, Verbs: r.Verbs, Namespace: r.Namespace})
	}
	if err := pr.Update(ctx, p); err != nil {
		return nil, err
	}
	return &generated.PolicyUpdateResponse{Policy: req.Policy}, nil
}

// PolicyDelete deletes a policy
func (s *AdminService) PolicyDelete(ctx context.Context, req *generated.PolicyDeleteRequest) (*generated.PolicyDeleteResponse, error) {
	pr := repos.NewPolicyRepo(s.st)
	name := req.Name
	if name == "" && req.Id != "" {
		name = req.Id
	}
	if err := pr.Delete(ctx, name); err != nil {
		return nil, err
	}
	return &generated.PolicyDeleteResponse{Deleted: true}, nil
}

// PolicyGet fetches a policy
func (s *AdminService) PolicyGet(ctx context.Context, req *generated.PolicyGetRequest) (*generated.PolicyGetResponse, error) {
	pr := repos.NewPolicyRepo(s.st)
	name := req.Name
	if name == "" && req.Id != "" {
		name = req.Id
	}
	p, err := pr.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	gp := &generated.Policy{Id: p.ID, Name: p.Name, Description: p.Description, Builtin: p.Builtin}
	for _, r := range p.Rules {
		gp.Rules = append(gp.Rules, &generated.PolicyRule{Resource: r.Resource, Verbs: r.Verbs, Namespace: r.Namespace})
	}
	return &generated.PolicyGetResponse{Policy: gp}, nil
}

// PolicyList lists policies
func (s *AdminService) PolicyList(ctx context.Context, _ *generated.PolicyListRequest) (*generated.PolicyListResponse, error) {
	pr := repos.NewPolicyRepo(s.st)
	ps, err := pr.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []*generated.Policy
	for _, p := range ps {
		gp := &generated.Policy{Id: p.ID, Name: p.Name, Description: p.Description, Builtin: p.Builtin}
		for _, r := range p.Rules {
			gp.Rules = append(gp.Rules, &generated.PolicyRule{Resource: r.Resource, Verbs: r.Verbs, Namespace: r.Namespace})
		}
		out = append(out, gp)
	}
	return &generated.PolicyListResponse{Policies: out}, nil
}

// TokenList lists tokens (admin-only). Does not return secrets.
func (s *AdminService) TokenList(ctx context.Context, _ *generated.TokenListRequest) (*generated.TokenListResponse, error) {
	tr := repos.NewTokenRepo(s.st)
	list, err := tr.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*generated.TokenInfo, 0, len(list))
	for _, t := range list {
		ti := &generated.TokenInfo{
			Id:          t.ID,
			Name:        t.Name,
			SubjectId:   t.SubjectID,
			SubjectType: t.SubjectType,
			Description: t.Description,
			IssuedAt:    t.IssuedAt.Unix(),
			Revoked:     t.Revoked,
			Kind:        string(t.Kind),
		}
		if t.ExpiresAt != nil {
			ti.ExpiresAt = t.ExpiresAt.Unix()
		}
		if t.LastUsedAt != nil {
			ti.LastUsedAt = t.LastUsedAt.Unix()
		}
		out = append(out, ti)
	}
	return &generated.TokenListResponse{Tokens: out}, nil
}

// Registry admin RPCs
func (s *AdminService) ListRegistries(ctx context.Context, _ *generated.ListRegistriesRequest) (*generated.ListRegistriesResponse, error) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	var out []*generated.RegistryConfig
	if viper.IsSet("docker.registries") {
		var regs []map[string]any
		if err := viper.UnmarshalKey("docker.registries", &regs); err == nil {
			for _, r := range regs {
				rc := buildRegistryFromMap(r)
				out = append(out, rc)
			}
		}
	}
	return &generated.ListRegistriesResponse{Registries: out}, nil
}

func buildRegistryFromMap(r map[string]any) *generated.RegistryConfig {
	rc := &generated.RegistryConfig{}
	if name, ok := r["name"].(string); ok {
		rc.Name = name
	}
	if reg, ok := r["registry"].(string); ok {
		rc.Registry = reg
	}
	if authMap, ok := r["auth"].(map[string]any); ok {
		authMap = normalizeAuthMap(authMap)
		a := &generated.RegistryAuthConfig{Data: map[string]string{}}
		if v, ok := authMap["type"].(string); ok {
			a.Type = v
		}
		if v, ok := authMap["username"].(string); ok {
			a.Username = v
		}
		if v, ok := authMap["password"].(string); ok {
			a.Password = redactSecret(v)
		}
		if v, ok := authMap["token"].(string); ok {
			a.Token = redactSecret(v)
		}
		if v, ok := authMap["region"].(string); ok {
			a.Region = v
		}
		if ref := fromSecretRef(authMap["fromSecret"]); ref != "" {
			a.FromSecret = ref
		}
		if v, ok := authMap["bootstrap"].(bool); ok {
			a.Bootstrap = v
		}
		if v, ok := authMap["manage"].(string); ok {
			a.Manage = v
		}
		if v, ok := authMap["immutable"].(bool); ok {
			a.Immutable = v
		}
		if dm, ok := authMap["data"].(map[string]any); ok {
			for k, val := range dm {
				if sv, ok := val.(string); ok {
					a.Data[k] = redactSecret(sv)
				}
			}
		}
		rc.Auth = a
	}
	return rc
}

// redactedMask is what the read RPCs emit in place of a credential. Update must
// treat an incoming value equal to it as "unchanged" so a list/get -> update
// round-trip never stores the mask as the real secret.
const redactedMask = "***redacted***"

// checkRegistryResolvable refuses a registry whose fromSecret cannot be
// resolved now, so add/update never write a runefile entry the puller will
// silently fail on. A bootstrap entry is exempt: its secret is created from
// inline data at startup and need not exist yet.
func (s *AdminService) checkRegistryResolvable(ctx context.Context, rc *generated.RegistryConfig, alreadyBootstrap bool, effectiveType string) error {
	auth := rc.GetAuth()
	if auth == nil {
		return nil
	}
	ref := auth.GetFromSecret()
	// A bootstrap entry is exempt — its secret is created from inline data at
	// startup and need not exist yet — whether the caller repeats --bootstrap-auth
	// (auth.GetBootstrap()) or the stored entry is already bootstrap.
	if ref == "" || auth.GetBootstrap() || alreadyBootstrap {
		return nil
	}
	rr, err := types.ParseResourceRefWithDefaults(ref, types.ResourceTypeSecret, "system")
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "fromSecret %q is not a valid secret reference: %v", ref, err)
	}
	sec, err := repos.NewSecretRepo(s.st).Get(ctx, rr.Namespace, rr.Name)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "fromSecret %q: secret not found", ref)
	}
	if _, ok := registryauth.InferAuthFields(sec.Data); !ok {
		// ECR/GCP can authenticate through the node's IAM role or service
		// account, so a secret with no explicit credential is still usable — this
		// matches what startup keeps (see processRegistryAuth). effectiveType is
		// the kind this write settles on (the request's --type, else the stored
		// type, else ecr inferred from a region), so a keyless ECR reference added
		// or updated without an explicit --type is accepted just as startup keeps
		// it. Any other type needs a credential in the secret.
		if effectiveType != "ecr" && effectiveType != "gcp" {
			return status.Errorf(codes.FailedPrecondition, "fromSecret %q carries no usable registry credential", ref)
		}
	}
	return nil
}

// effectiveAuthType is the kind a write settles on: the request's explicit
// --type, else the stored type, else ecr when a region is present (region
// implies ECR). Used so the resolvable check and the canonicalize agree on the
// kind even when the caller gives no --type.
func effectiveAuthType(in *generated.RegistryAuthConfig, storedType, storedRegion string) string {
	if t := in.GetType(); t != "" {
		return t // an explicit --type always wins
	}
	// A --region in the command marks a cloud entry: ECR, unless the stored type
	// is already GCP (also region-bearing), which a bare --region keeps. This is
	// why `--region` switches a basic/token/none entry to ECR rather than silently
	// dropping the region.
	if in.GetRegion() != "" {
		if storedType == "gcp" {
			return "gcp"
		}
		return "ecr"
	}
	if storedType != "" {
		return storedType
	}
	if storedRegion != "" {
		return "ecr"
	}
	return ""
}

// redactSecret masks a credential value for display. The registry read RPCs
// (list, get) must never return a password, token, or inline data value, and
// there is deliberately no option to reveal them. An empty value stays empty so
// callers can still tell an unset field from a set one.
func redactSecret(v string) string {
	if v == "" {
		return ""
	}
	return redactedMask
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func mapOf(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func boolOf(v any) bool {
	b, _ := v.(bool)
	return b
}

// nonMask reports whether v is a real new value: non-empty and not the mask the
// read RPCs emit in place of a stored secret.
func nonMask(v string) bool { return v != "" && v != redactedMask }

// fromSecretRef returns the secret reference an entry's fromSecret names, as a
// string, whether it was written as a plain string ("name" or "ns/name") or as
// the map form (`fromSecret: {name: …, namespace: …}`) that the runefile and the
// startup resolver also accept. Read calls (list/get/status/test) and the
// kind check use it so a map-form reference isn't mistaken for "no credential".
func fromSecretRef(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		name := asString(x["name"])
		if name == "" {
			return ""
		}
		if ns := asString(x["namespace"]); ns != "" {
			return ns + "/" + name
		}
		return name
	}
	return ""
}

// credentialKeys is every credential-bearing key an entry may carry — every
// inline spelling plus the fromSecret reference, the bootstrap seed, and the
// cloud-identity fields. canonicalizeAuthByKind deletes the ones that don't
// belong to the entry's kind; `type`, `manage` and `immutable` are metadata and
// are never touched here.
var credentialKeys = []string{
	"username", "password", "user", "pass", "token", "tok", "dockerconfigjson",
	"fromSecret", "data", "bootstrap", "region",
	"awsAccessKeyId", "awsSecretAccessKey", "awsSessionToken",
}

// resolveWriteKind sets auth["type"] from what the caller supplied, so a switch
// between kinds takes effect: an explicit --type wins; a fromSecret reference
// keeps the entry a fromSecret entry (its type still says what the secret holds);
// otherwise a token, a username/password, or a region each imply their kind. A
// caller that sent no credential at all (e.g. only --manage) leaves the stored
// kind untouched. Switching away from fromSecret drops the reference here so the
// following canonicalize settles on the inline kind.
func resolveWriteKind(auth map[string]any, in *generated.RegistryAuthConfig, storedType string) {
	switch {
	case nonMask(in.GetFromSecret()):
		switch {
		case nonMask(in.GetType()):
			auth["type"] = in.GetType()
		case nonMask(in.GetRegion()):
			// A region in the command marks a cloud entry; keep an existing GCP,
			// otherwise ECR.
			if asString(auth["type"]) != "gcp" {
				auth["type"] = "ecr"
			}
		case asString(auth["type"]) == "" && asString(auth["region"]) != "":
			auth["type"] = "ecr"
		}
	case nonMask(in.GetType()):
		auth["type"] = in.GetType()
		delete(auth, "fromSecret")
	case nonMask(in.GetToken()) && !nonMask(in.GetUsername()) && !nonMask(in.GetPassword()):
		auth["type"] = "token"
		delete(auth, "fromSecret")
	case nonMask(in.GetUsername()) || nonMask(in.GetPassword()):
		auth["type"] = "basic"
		delete(auth, "fromSecret")
	case nonMask(in.GetRegion()):
		// A bare --region on a cloud entry (ECR or GCP) is just a region change:
		// keep its kind and its fromSecret reference. On any other kind it marks a
		// switch to a cloud entry — set ECR and drop the stored login, rather than
		// discarding the region. The decision reads the *stored* type, not
		// auth["type"]: the new region would otherwise make normalizeAuthMap infer
		// ecr and mask a non-cloud origin.
		switch storedType {
		case "ecr", "gcp":
			// plain region change; reference preserved
		default:
			auth["type"] = "ecr"
			delete(auth, "fromSecret")
		}
	}
}

// canonicalizeAuthByKind keeps only the credential fields that belong to the
// entry's kind and deletes the rest, so no stale credential is ever left in the
// runefile after a write (a basic password beside a new token, a bootstrap seed
// after a switch to inline, anything under --type none). The kind is read from
// fromSecret (which takes precedence — the entry pulls through the secret
// whatever its type says it contains) and otherwise from the type
// normalizeAuthMap settled on.
func canonicalizeAuthByKind(auth map[string]any) {
	if auth == nil {
		return
	}
	keep := map[string]bool{}
	switch {
	case fromSecretRef(auth["fromSecret"]) != "":
		keep["fromSecret"] = true
		keep["region"] = true // an ecr/gcp secret reference may carry a region
		if boolOf(auth["bootstrap"]) {
			keep["bootstrap"] = true
			keep["data"] = true // the seed startup reads to create the secret
		}
	default:
		switch asString(auth["type"]) {
		case "none":
			// no credential of any kind
		case "ecr", "gcp":
			keep["region"] = true
			keep["awsAccessKeyId"] = true
			keep["awsSecretAccessKey"] = true
			keep["awsSessionToken"] = true
		case "token":
			keep["token"] = true
			keep["tok"] = true
		case "dockerconfigjson":
			keep["dockerconfigjson"] = true
		case "basic":
			keep["username"] = true
			keep["password"] = true
			keep["user"] = true
			keep["pass"] = true
		}
	}
	for _, k := range credentialKeys {
		if !keep[k] {
			delete(auth, k)
		}
	}
}

func (s *AdminService) GetRegistry(ctx context.Context, req *generated.GetRegistryRequest) (*generated.GetRegistryResponse, error) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	name := req.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	for _, r := range regs {
		if rname, ok := r["name"].(string); ok && rname == name {
			rc := buildRegistryFromMap(r)
			return &generated.GetRegistryResponse{Registry: rc}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "registry not found")
}

// copyAuthMap returns a copy of an auth map so callers never mutate the maps
// UnmarshalKey hands back — those can be viper's own, read concurrently by the
// puller and other RPCs. Only the top level and the one nested map (data) need
// copying; the rest are scalars.
func copyAuthMap(in map[string]any) map[string]any {
	a := make(map[string]any, len(in))
	for k, v := range in {
		a[k] = v
	}
	if dm, ok := a["data"].(map[string]any); ok {
		cp := make(map[string]any, len(dm))
		for k, v := range dm {
			cp[k] = v
		}
		a["data"] = cp
	}
	return a
}

func normalizeAuthMap(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	a := copyAuthMap(in)
	// Harmonize key spelling to canonical fromSecret. Viper lowercases keys it
	// loads from the runefile (fromSecret -> fromsecret), while an entry this
	// process wrote via viper.Set keeps camelCase, so the same field can arrive
	// under either spelling; operators may also write snake_case. Collapse them
	// so every reader can look up one key.
	for _, alt := range []string{"from_secret", "fromsecret"} {
		if v, ok := a[alt]; ok {
			if _, exists := a["fromSecret"]; !exists {
				a["fromSecret"] = v
			}
			delete(a, alt)
		}
	}
	// infer type if missing
	if _, ok := a["type"]; !ok || a["type"] == "" {
		if tok, ok := a["token"].(string); ok && tok != "" {
			a["type"] = "token"
		} else if _, ok := a["username"].(string); ok {
			if _, ok := a["password"].(string); ok {
				a["type"] = "basic"
			}
		} else if reg, ok := a["region"].(string); ok && reg != "" {
			a["type"] = "ecr"
		}
	}
	return a
}

func (s *AdminService) AddRegistry(ctx context.Context, req *generated.AddRegistryRequest) (*generated.AddRegistryResponse, error) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	rc := req.GetRegistry()
	if rc == nil || rc.GetName() == "" || rc.GetRegistry() == "" {
		return nil, status.Error(codes.InvalidArgument, "name and registry are required")
	}
	// No stored entry on add, so the effective type is the request's own (region
	// implying ecr). Keyless ECR via a fromSecret with no explicit --type is
	// accepted here, matching what startup keeps and what update allows.
	if err := s.checkRegistryResolvable(ctx, rc, false, effectiveAuthType(rc.GetAuth(), "", "")); err != nil {
		return nil, err
	}
	// --data is the bootstrap seed; it is meaningless without --bootstrap-auth.
	// Refuse rather than store an entry that silently ignores it.
	if len(rc.GetAuth().GetData()) > 0 && !rc.GetAuth().GetBootstrap() {
		return nil, status.Error(codes.InvalidArgument,
			"--data is the seed for a bootstrap secret; pass --bootstrap-auth as well, or omit --data")
	}
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	for _, r := range regs {
		if rname, ok := r["name"].(string); ok && rname == rc.GetName() {
			return nil, status.Error(codes.AlreadyExists, "registry name already exists")
		}
	}
	entry := map[string]any{"name": rc.GetName(), "registry": rc.GetRegistry()}
	if rc.Auth != nil {
		auth := map[string]any{}
		if v := rc.Auth.GetType(); v != "" {
			auth["type"] = v
		}
		if v := rc.Auth.GetUsername(); v != "" {
			auth["username"] = v
		}
		if v := rc.Auth.GetPassword(); v != "" && v != redactedMask {
			auth["password"] = v
		}
		if v := rc.Auth.GetToken(); v != "" && v != redactedMask {
			auth["token"] = v
		}
		if v := rc.Auth.GetRegion(); v != "" {
			auth["region"] = v
		}
		if v := rc.Auth.GetFromSecret(); v != "" {
			auth["fromSecret"] = v
		}
		if rc.Auth.GetBootstrap() {
			auth["bootstrap"] = true
		}
		if v := rc.Auth.GetManage(); v != "" {
			auth["manage"] = v
		}
		if rc.Auth.GetImmutable() {
			auth["immutable"] = true
		}
		if len(rc.Auth.GetData()) > 0 {
			data := map[string]any{}
			for k, v := range rc.Auth.GetData() {
				if v != "" && v != redactedMask {
					data[k] = v
				}
			}
			if len(data) > 0 {
				auth["data"] = data
			}
		}
		// Keep only the fields of the entry's kind, so an inline value supplied
		// beside a fromSecret (ignored by the puller, left in the plaintext
		// runefile) or alongside the wrong --type never persists.
		auth = normalizeAuthMap(auth)
		resolveWriteKind(auth, rc.Auth, "")
		canonicalizeAuthByKind(auth)
		entry["auth"] = auth
	}
	regs = append(regs, entry)
	viper.Set("docker.registries", regs)
	if err := viper.WriteConfig(); err != nil {
		s.logger.Warn("Failed to write runefile config", log.Err(err))
	}
	return &generated.AddRegistryResponse{Registry: rc}, nil
}

// seedUsableError refuses a bootstrap seed that cannot authenticate on its own: a
// lone password or a lone username (a half-basic credential) with no token or
// docker config to stand in for the pair. A token, a docker config, or a
// username+password pair is usable; any other shape is left for the kind-specific
// resolvable/bootstrap checks. Mirrors the lone --password / --username refusal.
func seedUsableError(seed map[string]any) error {
	has := func(keys ...string) bool {
		for _, k := range keys {
			if asString(seed[k]) != "" {
				return true
			}
		}
		return false
	}
	hasUser := has("username", "user")
	hasPass := has("password", "pass")
	if has("token", "tok", "dockerconfigjson", "identitytoken") || (hasUser && hasPass) {
		return nil
	}
	if hasPass && !hasUser {
		return status.Error(codes.InvalidArgument,
			"a password with no username cannot authenticate; include a username in --data, or omit --data to reference the secret as it is")
	}
	if hasUser && !hasPass {
		return status.Error(codes.InvalidArgument,
			"a username with no password cannot authenticate; include a password in --data, or omit --data to reference the secret as it is")
	}
	return nil
}

// resolveBootstrapSeed decides, in one place, what bootstrap seed a registry
// update writes — the invariant that stops an update from overwriting a shared
// secret. When the update points the entry at a different fromSecret, the new
// secret is seeded only by credentials supplied unmasked in THIS request;
// nothing is carried over from the secret the entry used to name. Otherwise a
// re-point that brought no fresh credentials would, at the next start, write the
// old login into the secret the entry now names — overwriting it, not recreating
// the old one.
//
// Only unmasked values count as a new seed: the read RPCs emit a redaction mask,
// so a list/get -> update round-trip that echoes masked data (or a hand-written
// fromSecret entry whose data is all masked) supplies no new seed and is accepted
// rather than refused — the entry keeps its stored seed, or, on a non-bootstrap
// reference, its unused inline data is dropped downstream. reqData is the
// request's data map; oldData is the entry's stored seed;
// refChanged is true when the request names a different fromSecret; reqBootstrap
// is --bootstrap-auth; wasBootstrap is the stored flag.
//
// It returns whether the written entry is a bootstrap entry and the seed to
// store (nil when it is not), or an error when the request cannot be satisfied
// without reusing the old seed or silently dropping --data.
func resolveBootstrapSeed(oldData map[string]any, reqData map[string]string, refChanged, reqBootstrap, wasBootstrap bool) (bootstrap bool, seed map[string]any, err error) {
	newData := map[string]any{}
	for k, v := range reqData {
		if nonMask(v) {
			newData[k] = v
		}
	}
	switch {
	case reqBootstrap:
		// an explicit bootstrap request: resolved below
	case wasBootstrap && refChanged && len(newData) == 0:
		// Re-pointed at a different secret with no new seed: the entry becomes a
		// plain reference to the new secret, dropping the old seed entirely.
		return false, nil, nil
	case wasBootstrap:
		// stays a bootstrap entry
	default:
		// not a bootstrap entry; --data would be silently ignored by the puller.
		if len(newData) > 0 {
			return false, nil, status.Error(codes.InvalidArgument,
				"--data is the seed for a bootstrap secret; pass --bootstrap-auth to create one, or omit --data")
		}
		return false, nil, nil
	}
	if refChanged {
		if len(newData) == 0 {
			return false, nil, status.Error(codes.InvalidArgument,
				"a new --from-secret with --bootstrap-auth has no credentials to seed it; pass --data, or drop --bootstrap-auth to reference an existing secret")
		}
		// A re-point carries nothing from the old seed, so the new data must be a
		// usable credential on its own. A lone password (or lone username) can't
		// authenticate, and seeding it would replace the working secret with half a
		// credential — refuse it, as a lone --password is refused.
		if err := seedUsableError(newData); err != nil {
			return false, nil, err
		}
		return true, newData, nil
	}
	// Same reference: this request's unmasked data overlays the stored seed.
	merged := map[string]any{}
	for k, v := range oldData {
		merged[k] = v
	}
	for k, v := range newData {
		merged[k] = v
	}
	if len(merged) == 0 {
		return true, nil, nil
	}
	return true, merged, nil
}

func (s *AdminService) UpdateRegistry(ctx context.Context, req *generated.UpdateRegistryRequest) (*generated.UpdateRegistryResponse, error) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	rc := req.GetRegistry()
	if rc == nil || rc.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	// A stored bootstrap entry is exempt from the resolvable check: its secret is
	// created at startup, so re-pointing or editing it must not demand the secret
	// exist now. The stored type/region feed the effective kind, so re-pointing a
	// stored ECR entry with --from-secret (no --type) is accepted.
	existingBootstrap := false
	existingType, existingRegion, existingFromSecret := "", "", ""
	var existingData map[string]any
	for _, r := range regs {
		if asString(r["name"]) == rc.GetName() {
			ea := normalizeAuthMap(mapOf(r["auth"]))
			existingBootstrap = boolOf(ea["bootstrap"])
			existingType = asString(ea["type"])
			existingRegion = asString(ea["region"])
			existingFromSecret = fromSecretRef(ea["fromSecret"])
			existingData = mapOf(ea["data"])
			break
		}
	}
	cmdRef := ""
	if nonMask(rc.GetAuth().GetFromSecret()) {
		cmdRef = fromSecretRef(rc.GetAuth().GetFromSecret())
	}
	refChanged := nonMask(rc.GetAuth().GetFromSecret()) && cmdRef != existingFromSecret
	willBootstrap, seed, err := resolveBootstrapSeed(existingData, rc.GetAuth().GetData(), refChanged, rc.GetAuth().GetBootstrap(), existingBootstrap)
	if err != nil {
		return nil, err
	}
	// A bootstrap entry is exempt from the resolvable check: its secret is created
	// at startup, so re-pointing or editing it must not demand the secret exist now.
	if err := s.checkRegistryResolvable(ctx, rc, willBootstrap, effectiveAuthType(rc.GetAuth(), existingType, existingRegion)); err != nil {
		return nil, err
	}
	updated := false
	for i, r := range regs {
		if rname, ok := r["name"].(string); ok && rname == rc.GetName() {
			entry := map[string]any{"name": rc.GetName(), "registry": utils.PickFirstNonEmpty(rc.GetRegistry(), asString(r["registry"]))}
			if rc.Auth != nil {
				// Seed from the existing auth so a field the caller didn't send
				// is preserved (a partial update must not drop the stored
				// password), then overlay provided values. A value equal to the
				// redaction mask means "unchanged": the read RPCs emit that mask,
				// so a list/get -> update round-trip must never write it back.
				auth := normalizeAuthMap(mapOf(r["auth"]))
				if auth == nil {
					auth = map[string]any{}
				}
				// A lone username or a lone password can't authenticate. Refuse
				// either on its own when the entry has no counterpart to pair it with
				// (a fromSecret, token, or cloud entry): applying it would drop the
				// working credential (resolveWriteKind switches the entry to basic and
				// canonicalize clears fromSecret/token) and store an unusable
				// half-basic entry. A basic entry that already has the counterpart is
				// fine — that's an ordinary rotation.
				onlyPassword := nonMask(rc.Auth.GetPassword()) && !nonMask(rc.Auth.GetUsername())
				onlyUsername := nonMask(rc.Auth.GetUsername()) && !nonMask(rc.Auth.GetPassword())
				loneBasicField := (onlyPassword || onlyUsername) &&
					!nonMask(rc.Auth.GetToken()) && !nonMask(rc.Auth.GetFromSecret())
				hasUser := asString(auth["username"]) != "" || asString(auth["user"]) != ""
				hasPass := asString(auth["password"]) != "" || asString(auth["pass"]) != ""
				if loneBasicField && onlyPassword && !hasUser {
					return nil, status.Error(codes.InvalidArgument,
						"a password with no username cannot authenticate; pass --username as well")
				}
				if loneBasicField && onlyUsername && !hasPass {
					return nil, status.Error(codes.InvalidArgument,
						"a username with no password cannot authenticate; pass --password as well")
				}
				set := func(key, v string) {
					if nonMask(v) {
						auth[key] = v
					}
				}
				set("type", rc.Auth.GetType())
				set("username", rc.Auth.GetUsername())
				set("password", rc.Auth.GetPassword())
				set("token", rc.Auth.GetToken())
				set("region", rc.Auth.GetRegion())
				set("fromSecret", rc.Auth.GetFromSecret())
				set("manage", rc.Auth.GetManage())
				if rc.Auth.GetImmutable() {
					auth["immutable"] = true
				}
				// Apply the one seed decision made above: a bootstrap entry stores
				// exactly `seed` (for a re-point, only this request's new credentials —
				// never the old secret's), and a non-bootstrap entry carries no seed.
				delete(auth, "bootstrap")
				delete(auth, "data")
				if willBootstrap {
					auth["bootstrap"] = true
					if len(seed) > 0 {
						auth["data"] = seed
					}
				}
				// Settle the entry on one kind and keep only that kind's fields, so
				// no stale credential is left in the plaintext runefile: the puller
				// prefers fromSecret (an inline value beside it is ignored), a new
				// inline credential fully replaces the old so a rotation or a
				// basic<->token switch takes effect, a switch to a cloud-identity type
				// drops the old password, and --type none clears everything. A
				// bootstrap entry keeps its inline `data` — the seed startup uses to
				// create the referenced secret.
				auth = normalizeAuthMap(auth)
				resolveWriteKind(auth, rc.Auth, existingType)
				canonicalizeAuthByKind(auth)
				entry["auth"] = auth
			} else if a, ok := r["auth"].(map[string]any); ok {
				entry["auth"] = normalizeAuthMap(a)
			}
			regs[i] = entry
			updated = true
			break
		}
	}
	if !updated {
		return nil, status.Error(codes.NotFound, "registry not found")
	}
	viper.Set("docker.registries", regs)
	if err := viper.WriteConfig(); err != nil {
		s.logger.Warn("Failed to write runefile config", log.Err(err))
	}
	return &generated.UpdateRegistryResponse{Registry: rc}, nil
}

func (s *AdminService) RemoveRegistry(ctx context.Context, req *generated.RemoveRegistryRequest) (*generated.RemoveRegistryResponse, error) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	name := req.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	var out []map[string]any
	deleted := false
	for _, r := range regs {
		if rname, ok := r["name"].(string); ok && rname == name {
			deleted = true
			continue
		}
		out = append(out, r)
	}
	if !deleted {
		return nil, status.Error(codes.NotFound, "registry not found")
	}
	viper.Set("docker.registries", out)
	if err := viper.WriteConfig(); err != nil {
		s.logger.Warn("Failed to write runefile config", log.Err(err))
	}
	return &generated.RemoveRegistryResponse{Deleted: true}, nil
}

// BootstrapAuth creates the referenced Secret for each selected entry that
// carries inline bootstrap data, copying that credential into the encrypted
// secret store (the inline data stays in the runefile — it is the seed read on
// every startup). It deliberately writes nothing back to the runefile: persisting
// a resolved fromSecret value or an expanded ${ENV} value there would put that
// credential in plaintext on disk. Entries stay as the operator wrote them; the
// runtime resolves fromSecret references in memory at startup.
func (s *AdminService) BootstrapAuth(ctx context.Context, req *generated.BootstrapAuthRequest) (*generated.BootstrapAuthResponse, error) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	if len(regs) == 0 {
		return &generated.BootstrapAuthResponse{Updated: 0}, nil
	}
	nameFilter := req.GetName()
	typeFilter := req.GetType()
	all := req.GetAll()
	updated := int32(0)

	secRepo := repos.NewSecretRepo(s.st)
	for _, r := range regs {
		a := normalizeAuthMap(mapOf(r["auth"]))
		selected := all ||
			(nameFilter != "" && asString(r["name"]) == nameFilter) ||
			(typeFilter != "" && a != nil && asString(a["type"]) == typeFilter)
		if !selected || a == nil {
			continue
		}
		fromSecret := fromSecretRef(a["fromSecret"])
		if fromSecret == "" || !boolOf(a["bootstrap"]) {
			continue
		}
		data := map[string]string{}
		if dm, ok := a["data"].(map[string]any); ok {
			for k, val := range dm {
				if sv, ok := val.(string); ok {
					data[k] = os.ExpandEnv(sv)
				}
			}
		}
		if len(data) == 0 {
			continue
		}
		rr, err := types.ParseResourceRefWithDefaults(fromSecret, types.ResourceTypeSecret, "system")
		if err != nil {
			return nil, err
		}
		if err := s.bootstrapRegistrySecret(ctx, secRepo, rr.Namespace, rr.Name, data, boolOf(a["immutable"]), asString(a["manage"])); err != nil {
			s.logger.Warn("Failed to bootstrap registry secret", log.Str("registry", asString(r["name"])), log.Err(err))
			continue
		}
		updated++
	}
	return &generated.BootstrapAuthResponse{Updated: updated}, nil
}

// resolveRegistrySecret loads the secret at ns/name and writes the credential
// it carries into auth, via the same inference the puller and startup use so
// there is one definition of a "usable" registry credential. Used only to
// exercise a fromSecret entry (TestRegistry); it persists nothing.
func (s *AdminService) resolveRegistrySecret(ctx context.Context, secRepo *repos.SecretRepo, ns, name string, auth map[string]any) error {
	sc, err := secRepo.Get(ctx, ns, name)
	if err != nil {
		return err
	}
	fields, ok := registryauth.InferAuthFields(sc.Data)
	if !ok {
		return fmt.Errorf("registry secret %q carries no usable credential", name)
	}
	for k, v := range fields {
		auth[k] = v
	}
	return nil
}

func (s *AdminService) bootstrapRegistrySecret(ctx context.Context, secRepo *repos.SecretRepo, ns, name string, data map[string]string, immutable bool, manage string) error {
	existing, err := secRepo.Get(ctx, ns, name)
	if err != nil {
		// create
		sec := &types.Secret{Name: name, Namespace: ns, Data: data, Type: "static"}
		return secRepo.Create(ctx, sec)
	}
	if immutable {
		return nil
	}
	if manage == "ignore" {
		return nil
	}
	// Keep the owner: a runeset may own this secret, and dropping the stamp
	// would make its next cast see it as replaced.
	sec := &types.Secret{Name: name, Namespace: ns, Data: data, Type: existing.Type, OwnedBy: existing.OwnedBy}
	return secRepo.Update(ctx, ns, name, sec)
}

func (s *AdminService) TestRegistry(ctx context.Context, req *generated.TestRegistryRequest) (*generated.TestRegistryResponse, error) {
	name := req.GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	// Read the entry and resolve its fromSecret under the lock (both touch shared
	// state — viper's maps and the secret store), then release it before the
	// provider's Resolve, which can make a slow cloud call (ECR/GCP). Holding the
	// lock across that call would block every other registry RPC, e.g. list, for
	// the duration.
	resolved, early, err := func() (map[string]any, *generated.TestRegistryResponse, error) {
		s.registryMu.Lock()
		defer s.registryMu.Unlock()
		var regs []map[string]any
		_ = viper.UnmarshalKey("docker.registries", &regs)
		var target map[string]any
		for _, r := range regs {
			if rname, ok := r["name"].(string); ok && rname == name {
				target = r
				break
			}
		}
		if target == nil {
			return nil, nil, status.Error(codes.NotFound, "registry not found")
		}
		resolved := map[string]any{"name": target["name"], "registry": target["registry"]}
		if auth := normalizeAuthMap(mapOf(target["auth"])); auth != nil {
			ra := map[string]any{}
			for k, v := range auth {
				ra[k] = v
			}
			if fs := fromSecretRef(auth["fromSecret"]); fs != "" {
				rr, perr := types.ParseResourceRefWithDefaults(fs, types.ResourceTypeSecret, "system")
				if perr != nil {
					return nil, &generated.TestRegistryResponse{Ok: false, Message: fmt.Sprintf("fromSecret %q: %v", fs, perr)}, nil
				}
				if rerr := s.resolveRegistrySecret(ctx, repos.NewSecretRepo(s.st), rr.Namespace, rr.Name, ra); rerr != nil {
					// The entry points at a secret the puller can't use (missing, or no
					// usable credential). Report it rather than silently testing an
					// anonymous pull that would look ok while real pulls fail. ECR/GCP
					// are exempt: they can still authenticate via the node's role.
					if t := asString(auth["type"]); t != "ecr" && t != "gcp" {
						return nil, &generated.TestRegistryResponse{Ok: false, Message: fmt.Sprintf("fromSecret %q: %v", fs, rerr)}, nil
					}
				}
				delete(ra, "fromSecret")
			}
			resolved["auth"] = ra
		}
		return resolved, nil, nil
	}()
	if err != nil {
		return nil, err
	}
	if early != nil {
		return early, nil
	}

	providers := registryauth.BuildProviders(ctx, []map[string]any{resolved})
	if len(providers) == 0 {
		return &generated.TestRegistryResponse{Ok: false, Message: "no provider for registry"}, nil
	}
	// Attempt to resolve auth; providers that need network may do so internally.
	p := providers[0]
	if _, err := p.Resolve(ctx, "", req.GetImageRef()); err != nil {
		return &generated.TestRegistryResponse{Ok: false, Message: err.Error()}, nil
	}
	return &generated.TestRegistryResponse{Ok: true, Message: "ok"}, nil
}

func (s *AdminService) RegistriesStatus(ctx context.Context, _ *generated.RegistriesStatusRequest) (*generated.RegistriesStatusResponse, error) {
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	var regs []map[string]any
	_ = viper.UnmarshalKey("docker.registries", &regs)
	var out []*generated.RegistryRuntimeStatus
	for _, r := range regs {
		name := asString(r["name"])
		reg := asString(r["registry"])
		typ := ""
		authConfigured := false
		if a, ok := r["auth"].(map[string]any); ok {
			a = normalizeAuthMap(a)
			if t, ok := a["type"].(string); ok {
				typ = t
			}
			if typ != "" {
				authConfigured = true
			}
			if !authConfigured {
				// A fromSecret reference is configured auth even though the
				// credential lives in the secret store, not here — including the map
				// form (`fromSecret: {name, namespace}`).
				if fromSecretRef(a["fromSecret"]) != "" {
					authConfigured = true
				}
				if _, ok := a["token"].(string); ok {
					authConfigured = true
				}
				if _, ok := a["username"].(string); ok {
					authConfigured = true
				}
				if _, ok := a["dockerconfigjson"].(string); ok {
					authConfigured = true
				}
			}
		}
		out = append(out, &generated.RegistryRuntimeStatus{
			Name:            name,
			Registry:        reg,
			Type:            typ,
			AuthConfigured:  authConfigured,
			LastBootstrapAt: "",
			LastError:       "",
		})
	}
	return &generated.RegistriesStatusResponse{Registries: out}, nil
}

// PolicyAttachToSubject attaches a policy to a user subject (MVP: users only)
func (s *AdminService) PolicyAttachToSubject(ctx context.Context, req *generated.PolicyAttachToSubjectRequest) (*generated.PolicyAttachToSubjectResponse, error) {
	ur := repos.NewUserRepo(s.st)
	u, err := ur.GetByNameOrID(ctx, utils.PickFirstNonEmpty(req.SubjectId, req.SubjectName))
	if err != nil {
		return nil, err
	}
	pol := req.PolicyName
	if pol == "" && req.PolicyId != "" {
		pol = req.PolicyId
	}
	if err := s.ensureUserHasPolicy(ctx, ur, u, pol); err != nil {
		return nil, err
	}
	return &generated.PolicyAttachToSubjectResponse{Attached: true}, nil
}

// PolicyDetachFromSubject detaches a policy from a user subject (MVP: users only)
func (s *AdminService) PolicyDetachFromSubject(ctx context.Context, req *generated.PolicyDetachFromSubjectRequest) (*generated.PolicyDetachFromSubjectResponse, error) {
	ur := repos.NewUserRepo(s.st)
	u, err := ur.GetByNameOrID(ctx, utils.PickFirstNonEmpty(req.SubjectId, req.SubjectName))
	if err != nil {
		return nil, err
	}
	pol := req.PolicyName
	if pol == "" && req.PolicyId != "" {
		pol = req.PolicyId
	}
	var filtered []string
	for _, p := range u.Policies {
		if p != pol {
			filtered = append(filtered, p)
		}
	}
	u.Policies = filtered
	if err := ur.Update(ctx, u); err != nil {
		return nil, err
	}
	return &generated.PolicyDetachFromSubjectResponse{Detached: true}, nil
}

// UserCreate upserts a user and attaches policies (MVP)
func (s *AdminService) UserCreate(ctx context.Context, req *generated.UserCreateRequest) (*generated.UserCreateResponse, error) {
	ur := repos.NewUserRepo(s.st)
	// Try get by name; if not exists, create
	u, err := ur.GetByName(ctx, req.Name)
	if err != nil {
		u = &types.User{Name: req.Name, Email: req.Email}
		createdUser, err := ur.Create(ctx, u)
		if err != nil {
			return nil, err
		}
		u = createdUser
	} else {
		// update email if provided
		if req.Email != "" {
			u.Email = req.Email
		}
	}
	// attach policies (dedupe)
	seen := map[string]struct{}{}
	for _, p := range u.Policies {
		seen[p] = struct{}{}
	}
	for _, p := range req.Policies {
		seen[p] = struct{}{}
	}
	u.Policies = u.Policies[:0]
	for p := range seen {
		u.Policies = append(u.Policies, p)
	}
	if err := ur.Update(ctx, u); err != nil {
		return nil, err
	}
	return &generated.UserCreateResponse{User: &generated.Subject{Id: u.ID, Kind: "user", Name: u.Name, Email: u.Email, Policies: u.Policies}}, nil
}

// UserList lists users (subjects)
func (s *AdminService) UserList(ctx context.Context, _ *generated.UserListRequest) (*generated.UserListResponse, error) {
	var users []types.User
	if err := s.st.List(ctx, types.ResourceTypeUser, "system", &users); err != nil {
		return nil, err
	}
	var out []*generated.Subject
	for _, u := range users {
		uu := u
		out = append(out, &generated.Subject{Id: uu.ID, Kind: "user", Name: uu.Name, Email: uu.Email, Policies: uu.Policies})
	}
	return &generated.UserListResponse{Users: out}, nil
}

// --- Network status (RUNE-040) -------------------------------------------

// NetworkStatus returns the current ClusterNetwork CIDR plus VIP
// allocation summary. Returns Unavailable if the allocator hasn't been
// wired in (e.g. during startup or in tests that don't construct one).
func (s *AdminService) NetworkStatus(_ context.Context, _ *generated.NetworkStatusRequest) (*generated.NetworkStatusResponse, error) {
	if s.netSP == nil {
		return nil, status.Error(codes.Unavailable, "network status: VIP allocator not initialized")
	}
	cn, pending := s.netSP.Status()
	resp := &generated.NetworkStatusResponse{
		Cidr:            cn.CIDR,
		Allocations:     make([]*generated.NetworkAllocation, 0, len(cn.AllocatedVIPs)),
		FreeListSize:    uint32(len(cn.FreeList)), //nolint:gosec // G115: VIP free-list bounded by /16 cluster CIDR (~64K entries) which fits in uint32
		PendingReleases: uint32(pending),          //nolint:gosec // G115: same bound as FreeListSize
	}
	for sid, ip := range cn.AllocatedVIPs {
		resp.Allocations = append(resp.Allocations, &generated.NetworkAllocation{ServiceId: sid, Vip: ip})
	}
	if cn.CIDR != "" {
		resp.Capacity = capacityForCIDR(cn.CIDR)
	}
	return resp, nil
}

// capacityForCIDR returns the count of usable IPs in the CIDR
// (total - network - broadcast - gateway). Returns 0 on parse error.
func capacityForCIDR(cidr string) uint32 {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil || ipnet.IP.To4() == nil {
		return 0
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 {
		return 0
	}
	hostBits := uint(bits - ones) //nolint:gosec // G115: bits=32 and ones<=32 enforced by checks above
	if hostBits >= 32 {
		return 0
	}
	total := uint32(1) << hostBits
	if total <= 3 {
		return 0
	}
	return total - 3 // .0 network, .last broadcast, .1 gateway
}
