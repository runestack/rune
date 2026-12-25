package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/release"
	"github.com/runestack/rune/pkg/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CastPayloads carries the rendered resource objects for a Cast, keyed by
// OwnerRef.Key(). The CLI renders the castfile set into these before calling
// Cast; the server stamps ownership and applies them.
type CastPayloads struct {
	Services   map[string]*types.Service
	Secrets    map[string]*types.Secret
	Configmaps map[string]*types.Configmap
	Volumes    map[string]*types.Volume
}

// ReleaseClient talks to the ReleaseService for stateful runeset releases
// (RUNESET_STATEFUL_RELEASES.md): list, get, history, diff (Plan), uninstall
// (DeleteRelease), and rollback.
type ReleaseClient struct {
	client  *Client
	logger  log.Logger
	svc     generated.ReleaseServiceClient
	volumes generated.VolumeServiceClient
}

// NewReleaseClient creates a new release client.
func NewReleaseClient(client *Client) *ReleaseClient {
	return &ReleaseClient{
		client:  client,
		logger:  client.logger.WithComponent("release-client"),
		svc:     generated.NewReleaseServiceClient(client.conn),
		volumes: generated.NewVolumeServiceClient(client.conn),
	}
}

// GetLogger returns the logger for this client.
func (c *ReleaseClient) GetLogger() log.Logger { return c.logger }

// PlannedChange is a render-friendly projection of a single planned reconcile
// change returned by Plan.
type PlannedChange struct {
	ResourceType string
	Namespace    string
	Name         string
	Action       string
	Conflict     string
	// Owner is the release an adopted resource belongs to now, if any.
	Owner string
	// EndsKeep lists volumes that someone chose to keep and that the change takes
	// into use. Their reclaim policy applies once the cast is deployed.
	EndsKeep []types.OwnerRef
	Notes    []string
	// Replaces is the version of a service that the change replaces, empty if
	// there is none. It is nil if the server is too old to say.
	Replaces *ServiceVersion
}

// ServiceVersion tells two versions of a service apart. UpdatedAt is as in the
// service's metadata.
type ServiceVersion struct {
	TemplateGeneration int64
	UpdatedAt          string
}

// Plan is the render-friendly projection of a reconcile plan (diff).
type Plan struct {
	Release   string
	Namespace string
	Applyable bool
	// Revision is the release's revision this was planned against. It is 0 if
	// the release has none, or the server is too old to say.
	Revision int
	// CreatedAt is when that release was created.
	CreatedAt time.Time
	Changes   []PlannedChange
	// NoIngress says that nothing serves the addresses in expose.
	NoIngress bool
}

// ListReleases lists releases. namespace="" lists across all namespaces.
func (c *ReleaseClient) ListReleases(namespace string, includeUninstalled bool) ([]*types.Release, error) {
	req := &generated.ListReleasesRequest{Namespace: namespace, IncludeUninstalled: includeUninstalled}
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.ListReleases(ctx, req)
	if err != nil {
		return nil, convertGRPCError("list releases", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, fmt.Errorf("API error: %s", resp.Status.Message)
	}
	out := make([]*types.Release, 0, len(resp.Releases))
	for _, r := range resp.Releases {
		rel, err := protoToRelease(r)
		if err != nil {
			c.logger.Warn("Failed to convert release", log.Err(err))
			continue
		}
		out = append(out, rel)
	}
	return out, nil
}

// GetRelease retrieves a single release by name.
func (c *ReleaseClient) GetRelease(namespace, name string) (*types.Release, error) {
	rel, _, err := c.getRelease(&generated.GetReleaseRequest{Name: name, Namespace: namespace})
	return rel, err
}

// GetReleaseWithStrays also returns the resources that are marked as the
// release's own, but that no cast or delete of it will touch.
func (c *ReleaseClient) GetReleaseWithStrays(namespace, name string) (*types.Release, []types.OwnerRef, error) {
	return c.getRelease(&generated.GetReleaseRequest{Name: name, Namespace: namespace, Strays: true})
}

func (c *ReleaseClient) getRelease(req *generated.GetReleaseRequest) (*types.Release, []types.OwnerRef, error) {
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.GetRelease(ctx, req)
	if err != nil {
		statusErr, ok := status.FromError(err)
		if ok && statusErr.Code() == codes.NotFound {
			return nil, nil, fmt.Errorf("release %w: %s/%s", ErrNotFound, req.Namespace, req.Name)
		}
		return nil, nil, convertGRPCError("get release", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, nil, fmt.Errorf("API error: %s", resp.Status.Message)
	}
	rel, err := protoToRelease(resp.Release)
	return rel, protoToOwnerRefs(resp.Strays), err
}

// History returns the revision log of a release, newest first.
func (c *ReleaseClient) History(namespace, name string) ([]*types.Release, error) {
	req := &generated.HistoryRequest{Name: name, Namespace: namespace}
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.History(ctx, req)
	if err != nil {
		return nil, convertGRPCError("release history", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, fmt.Errorf("API error: %s", resp.Status.Message)
	}
	out := make([]*types.Release, 0, len(resp.Revisions))
	for _, r := range resp.Revisions {
		rel, err := protoToRelease(r)
		if err != nil {
			c.logger.Warn("Failed to convert release revision", log.Err(err))
			continue
		}
		out = append(out, rel)
	}
	return out, nil
}

// RevealValues fetches a revision's merged value set. revision <= 0 means the
// current one. Requires releases:reveal — values can carry the same plaintext
// secrets:reveal gates, so they do not ride along on History/GetRelease.
// Callers should check Release.HasValues first and skip this entirely when the
// revision recorded none.
func (c *ReleaseClient) RevealValues(namespace, name string, revision int) (map[string]interface{}, error) {
	req := &generated.RevealReleaseValuesRequest{
		Name:      name,
		Namespace: namespace,
		Revision:  int32(revision), //nolint:gosec // revision bounded by caller, as in RollbackRelease
	}
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.RevealReleaseValues(ctx, req)
	if err != nil {
		return nil, convertGRPCError("reveal release values", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, fmt.Errorf("API error: %s", resp.Status.Message)
	}
	vj := resp.GetValuesJson()
	if vj == "" {
		return nil, nil
	}
	return decodeValues(vj)
}

// decodeValues keeps whole numbers as integers. As floats, large ones would
// render in a template as 1e+06, not as they did when the revision was cast.
func decodeValues(valuesJSON string) (map[string]interface{}, error) {
	dec := json.NewDecoder(strings.NewReader(valuesJSON))
	dec.UseNumber()
	var values map[string]interface{}
	if err := dec.Decode(&values); err != nil {
		return nil, fmt.Errorf("decode release values: %w", err)
	}
	for k, v := range values {
		values[k] = plainNumbers(v)
	}
	return values, nil
}

func plainNumbers(v interface{}) interface{} {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		if f, err := t.Float64(); err == nil {
			return f
		}
		return t.String()
	case map[string]interface{}:
		for k, e := range t {
			t[k] = plainNumbers(e)
		}
	case []interface{}:
		for i, e := range t {
			t[i] = plainNumbers(e)
		}
	}
	return v
}

// Diff computes the reconcile plan for a release without applying it. Today the
// CLI exercises this for an already-recorded release by supplying its current
// desired ref set; the full render-from-source path lands with the cast PR.
func (c *ReleaseClient) Diff(namespace, name string, resources []types.OwnerRef) (*Plan, error) {
	spec := &generated.ReleaseSpec{Name: name, Namespace: namespace}
	for _, ref := range resources {
		spec.Resources = append(spec.Resources, &generated.OwnerRef{
			ResourceType: string(ref.ResourceType),
			Namespace:    ref.Namespace,
			Name:         ref.Name,
		})
	}
	req := &generated.PlanRequest{Spec: spec}
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.Plan(ctx, req)
	if err != nil {
		return nil, convertGRPCError("release diff", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, fmt.Errorf("API error: %s", resp.Status.Message)
	}
	return protoToPlan(resp.Plan), nil
}

// ErrDetachWouldPrune mirrors release.ErrDetachWouldPrune for callers that want
// to detect a refused-detach precondition without string matching.
var ErrDetachWouldPrune = release.ErrDetachWouldPrune

// ErrPlanChanged means the server changed nothing, because the cast would no
// longer do what its Expected plan says.
var ErrPlanChanged = release.ErrPlanChanged

// ErrCastTimeout means that a cast wasn't done within its timeout.
var ErrCastTimeout = errors.New("cast timed out")

// Expected is p in the form a cast's spec takes.
func (p *Plan) Expected() *release.Plan {
	out := &release.Plan{Release: p.Release, Namespace: p.Namespace, Revision: p.Revision, CreatedAt: p.CreatedAt}
	for _, ch := range p.Changes {
		out.Changes = append(out.Changes, release.PlannedChange{
			Ref:    types.OwnerRef{ResourceType: types.ResourceType(ch.ResourceType), Namespace: ch.Namespace, Name: ch.Name},
			Action: release.Action(ch.Action),
			Owner:  ch.Owner,

			EndsKeep: ch.EndsKeep,
		})
	}
	return out
}

// Cast runs a server-side reconcile for a fully-rendered release spec + payloads
// (C1: client renders, server plans+applies). It returns the recorded Release
// and the executed Plan. A plan with unresolved ownership conflicts, or a detach
// that would prune, surfaces as a FailedPrecondition carrying the Plan.
func (c *ReleaseClient) Cast(spec release.ReleaseSpec, payloads CastPayloads, timeout time.Duration) (*types.Release, *Plan, error) {
	pspec := specToProto(spec)
	pspec.Payloads = payloadsToProto(payloads)
	req := &generated.CastRequest{Spec: pspec}
	// Bound the whole release by the caller's --timeout (aggregate, §4) rather
	// than the default per-call timeout.
	if timeout <= 0 {
		timeout = c.client.options.CallTimeout
	}
	ctx, cancel := c.client.ContextWithTimeout(timeout)
	defer cancel()
	resp, err := c.svc.Cast(ctx, req)
	if err != nil {
		// FailedPrecondition carries an actionable plan (conflicts / detach-prune).
		var plan *Plan
		if resp != nil {
			plan = protoToPlan(resp.GetPlan())
		}
		if status.Code(err) == codes.DeadlineExceeded {
			// Its message is about the connection.
			return nil, plan, fmt.Errorf("%w after %s", ErrCastTimeout, timeout)
		}
		return nil, plan, classifyCastError("cast", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, protoToPlan(resp.GetPlan()), fmt.Errorf("API error: %s", resp.Status.Message)
	}
	rel, err := protoToRelease(resp.GetRelease())
	if err != nil {
		return nil, protoToPlan(resp.GetPlan()), err
	}
	return rel, protoToPlan(resp.GetPlan()), nil
}

// PlanSpec computes the reconcile plan for a fully-rendered spec WITHOUT applying
// it — the online dry-run / `release diff` path (C4). Unlike Diff (which plans
// against a recorded release's owned set), this plans the freshly-rendered
// desired set from source.
func (c *ReleaseClient) PlanSpec(spec release.ReleaseSpec) (*Plan, error) {
	req := &generated.PlanRequest{Spec: specToProto(spec)}
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.Plan(ctx, req)
	if err != nil {
		return nil, convertGRPCError("plan", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, fmt.Errorf("API error: %s", resp.Status.Message)
	}
	plan := protoToPlan(resp.Plan)
	if plan != nil {
		plan.NoIngress = resp.NoIngress
	}
	return plan, nil
}

// classifyCastError maps a Cast gRPC error to a stable client error. The server
// reports detach-would-prune and conflicts as FailedPrecondition with the cause
// in the message; we re-surface ErrDetachWouldPrune as the typed sentinel.
func classifyCastError(op string, err error) error {
	if st, ok := status.FromError(err); ok {
		if st.Code() == codes.FailedPrecondition && strings.Contains(st.Message(), "detach") && strings.Contains(st.Message(), "prune") {
			return ErrDetachWouldPrune
		}
		if st.Code() == codes.Aborted {
			return ErrPlanChanged
		}
		if st.Code() == codes.FailedPrecondition {
			return errors.New(st.Message())
		}
	}
	return convertGRPCError(op, err)
}

// specToProto converts a pure-core release.ReleaseSpec into its proto form
// (without payloads — Cast adds those separately).
func specToProto(spec release.ReleaseSpec) *generated.ReleaseSpec {
	out := &generated.ReleaseSpec{
		Name:           spec.Name,
		Namespace:      spec.Namespace,
		Source:         sourceToProto(spec.Source),
		Manifest:       manifestToProto(spec.Manifest),
		RenderedDigest: spec.RenderedDigest,
		RollbackOf:     int32(spec.RollbackOf), //nolint:gosec // revision is a small monotonic counter
		Adopt:          spec.Options.Adopt,
		Detach:         spec.Detach,
		Atomic:         spec.Atomic,
		EndKeep:        spec.EndKeep,
		Move:           spec.Move,
		FileNamespaces: spec.FileNamespaces,
	}
	if len(spec.Values) > 0 {
		if b, err := json.Marshal(spec.Values); err == nil {
			out.ValuesJson = string(b)
		}
	}
	for _, d := range spec.Resources {
		out.Resources = append(out.Resources, &generated.OwnerRef{
			ResourceType: string(d.Ref.ResourceType),
			Namespace:    d.Ref.Namespace,
			Name:         d.Ref.Name,
		})
	}
	for _, d := range spec.Resources {
		mounted, templates := spec.Mounts[d.Ref.Key()], spec.Options.Uses[d.Ref.Key()].Templates
		if len(mounted.Claimed)+len(mounted.Made)+len(templates) == 0 {
			continue
		}
		m := &generated.ServiceMounts{Service: ownerRefToProto(d.Ref), Volumes: ownerRefsToProto(mounted.Claimed),
			Made: ownerRefsToProto(mounted.Made), Templates: map[string]string{}}
		for mount, policy := range templates {
			m.Templates[mount] = string(policy)
		}
		out.Mounts = append(out.Mounts, m)
	}
	out.ExpectedPlan = expectedPlanToProto(spec.Expected)
	return out
}

func expectedPlanToProto(p *release.Plan) *generated.Plan {
	if p == nil {
		return nil
	}
	out := &generated.Plan{
		Release:   p.Release,
		Namespace: p.Namespace,
		Revision:  int32(p.Revision), //nolint:gosec // revision is a small monotonic counter
		CreatedAt: p.CreatedAt.Format(time.RFC3339),
	}
	for _, ch := range p.Changes {
		out.Changes = append(out.Changes, &generated.PlannedChange{
			Ref: &generated.OwnerRef{
				ResourceType: string(ch.Ref.ResourceType),
				Namespace:    ch.Ref.Namespace,
				Name:         ch.Ref.Name,
			},
			Action: actionToProto(string(ch.Action)),
			Owner:  ch.Owner,

			EndsKeep: ownerRefsToProto(ch.EndsKeep),
		})
	}
	return out
}

func sourceToProto(s types.ReleaseSource) *generated.ReleaseSource {
	return &generated.ReleaseSource{
		Type:     string(s.Type),
		Location: s.Location,
		Ref:      s.Ref,
		Digest:   s.Digest,
	}
}

func manifestToProto(m types.RunesetManifest) *generated.RunesetManifest {
	out := &generated.RunesetManifest{
		Name:        m.Name,
		Version:     m.Version,
		Description: m.Description,
		Namespace:   m.Namespace,
	}
	if len(m.Defaults) > 0 {
		if b, err := json.Marshal(m.Defaults); err == nil {
			out.DefaultsJson = string(b)
		}
	}
	return out
}

func payloadsToProto(p CastPayloads) *generated.RenderedPayloads {
	out := &generated.RenderedPayloads{
		Services:   map[string]string{},
		Secrets:    map[string]string{},
		Configmaps: map[string]string{},
		Volumes:    map[string]string{},
	}
	for k, v := range p.Services {
		if b, err := json.Marshal(v); err == nil {
			out.Services[k] = string(b)
		}
	}
	for k, v := range p.Secrets {
		// Secret.Data is json:"-" (stored encrypted, never serialized in API
		// views), so a plain Marshal would ship every cast secret EMPTY.
		// MarshalSecretPayload carries the rendered values; the server decodes
		// symmetrically in protoToPayloads.
		if b, err := types.MarshalSecretPayload(v); err == nil {
			out.Secrets[k] = string(b)
		}
	}
	for k, v := range p.Configmaps {
		if b, err := json.Marshal(v); err == nil {
			out.Configmaps[k] = string(b)
		}
	}
	for k, v := range p.Volumes {
		if b, err := json.Marshal(v); err == nil {
			out.Volumes[k] = string(b)
		}
	}
	return out
}

// DeleteRelease uninstalls a release (soft by default; purge to forget — D4). It
// returns the volumes of the release that stay because they are kept on purpose.
// With keepVolumes, marked is false if the server is too old to mark them: then
// it left them all, but doesn't name them.
func (c *ReleaseClient) DeleteRelease(namespace, name string, keepVolumes, purge bool) (kept []*types.Volume, marked bool, err error) {
	if keepVolumes {
		if marked, err = c.checkVolumesKept(namespace, name, purge); err != nil {
			return nil, false, err
		}
	}
	req := &generated.DeleteReleaseRequest{
		Name:        name,
		Namespace:   namespace,
		KeepVolumes: keepVolumes,
		Purge:       purge,
	}
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.DeleteRelease(ctx, req)
	if err != nil {
		if st, ok := status.FromError(err); ok && st.Code() == codes.FailedPrecondition {
			return nil, false, errors.New(st.Message())
		}
		return nil, false, convertGRPCError("delete release", err)
	}
	if resp.Code != int32(codes.OK) {
		return nil, false, fmt.Errorf("API error: %s", resp.Message)
	}
	return protoToKeptVolumes(resp.GetKeptVolumes()), marked, nil
}

// CancelledCast is a cast that CancelRelease stopped.
type CancelledCast struct {
	Revision   int
	RolledBack bool // all of its changes were undone
	Unrecorded bool // it had changed nothing yet, not even the release
}

// CancelRelease stops the cast of a release that is in progress, or only the one
// of revision if that isn't 0, and waits until it has cleaned up.
func (c *ReleaseClient) CancelRelease(namespace, name string, revision int, timeout time.Duration) (*CancelledCast, error) {
	req := &generated.CancelReleaseRequest{Name: name, Namespace: namespace, Revision: int32(revision)} //nolint:gosec // revision bounded by caller
	ctx, cancel := c.client.ContextWithTimeout(timeout)
	defer cancel()
	resp, err := c.svc.CancelRelease(ctx, req)
	switch status.Code(err) {
	case codes.OK:
		return &CancelledCast{Revision: int(resp.GetRevision()), RolledBack: resp.GetRolledBack(), Unrecorded: resp.GetUnrecorded()}, nil
	case codes.FailedPrecondition:
		return nil, errors.New(status.Convert(err).Message())
	case codes.Unimplemented:
		return nil, errors.New("the server is too old to cancel a cast; update it first")
	case codes.DeadlineExceeded:
		return nil, fmt.Errorf("the cast was still stopping after %s; `rune release status %s -n %s` shows when it has", timeout, name, namespace)
	}
	return nil, convertGRPCError("cancel release", err)
}

// Rollback rolls a release forward to a prior revision. The server currently
// returns Unimplemented (the re-render path lands with the cast PR).
func (c *ReleaseClient) Rollback(namespace, name string, revision int) (*types.Release, error) {
	req := &generated.RollbackReleaseRequest{Name: name, Namespace: namespace, Revision: int32(revision)} //nolint:gosec // revision bounded by caller
	ctx, cancel := c.client.Context()
	defer cancel()
	resp, err := c.svc.Rollback(ctx, req)
	if err != nil {
		return nil, convertGRPCError("rollback release", err)
	}
	if resp.Status != nil && resp.Status.Code != int32(codes.OK) {
		return nil, fmt.Errorf("API error: %s", resp.Status.Message)
	}
	return protoToRelease(resp.Release)
}

// --- conversions ---

func protoToRelease(p *generated.Release) (*types.Release, error) {
	if p == nil {
		return nil, nil
	}
	rel := &types.Release{
		ID:             p.GetId(),
		Name:           p.GetName(),
		Namespace:      p.GetNamespace(),
		Status:         types.ReleaseStatus(p.GetStatus()),
		Revision:       int(p.GetRevision()),
		RenderedDigest: p.GetRenderedDigest(),
		RollbackOf:     int(p.GetRollbackOf()),
	}
	if src := p.GetSource(); src != nil {
		rel.Source = types.ReleaseSource{
			Type:     types.RunesetSourceType(src.GetType()),
			Location: src.GetLocation(),
			Ref:      src.GetRef(),
			Digest:   src.GetDigest(),
		}
	}
	if mf := p.GetManifest(); mf != nil {
		rel.Manifest = types.RunesetManifest{
			Name:        mf.GetName(),
			Version:     mf.GetVersion(),
			Description: mf.GetDescription(),
			Namespace:   mf.GetNamespace(),
		}
		if dj := mf.GetDefaultsJson(); dj != "" {
			_ = json.Unmarshal([]byte(dj), &rel.Manifest.Defaults)
		}
	}
	rel.HasValues = p.GetHasValues()
	for _, ref := range p.GetOwns() {
		rel.Owns = append(rel.Owns, protoToOwnerRef(ref))
	}
	for _, ref := range p.GetPendingPrune() {
		rel.PendingPrune = append(rel.PendingPrune, protoToOwnerRef(ref))
	}
	for _, ref := range p.GetReferences() {
		rel.References = append(rel.References, protoToOwnerRef(ref))
	}
	if ca := p.GetCreatedAt(); ca != "" {
		if t, err := time.Parse(time.RFC3339, ca); err == nil {
			rel.CreatedAt = t
		}
	}
	if ua := p.GetUpdatedAt(); ua != "" {
		if t, err := time.Parse(time.RFC3339, ua); err == nil {
			rel.UpdatedAt = t
		}
	}
	return rel, nil
}

func ownerRefToProto(r types.OwnerRef) *generated.OwnerRef {
	return &generated.OwnerRef{ResourceType: string(r.ResourceType), Namespace: r.Namespace, Name: r.Name}
}

func ownerRefsToProto(refs []types.OwnerRef) []*generated.OwnerRef {
	var out []*generated.OwnerRef
	for _, r := range refs {
		out = append(out, ownerRefToProto(r))
	}
	return out
}

func protoToOwnerRefs(refs []*generated.OwnerRef) []types.OwnerRef {
	var out []types.OwnerRef
	for _, r := range refs {
		out = append(out, protoToOwnerRef(r))
	}
	return out
}

func protoToOwnerRef(p *generated.OwnerRef) types.OwnerRef {
	return types.OwnerRef{
		ResourceType: types.ResourceType(p.GetResourceType()),
		Namespace:    p.GetNamespace(),
		Name:         p.GetName(),
	}
}

func protoToPlan(p *generated.Plan) *Plan {
	if p == nil {
		return nil
	}
	out := &Plan{
		Release:   p.GetRelease(),
		Namespace: p.GetNamespace(),
		Applyable: p.GetApplyable(),
		Revision:  int(p.GetRevision()),
	}
	// Older servers send none, and don't compare it either.
	out.CreatedAt, _ = time.Parse(time.RFC3339, p.GetCreatedAt())
	for _, ch := range p.GetChanges() {
		pc := PlannedChange{
			Action:   actionString(ch.GetAction()),
			Conflict: ch.GetConflictReason(),
			Notes:    ch.GetNotes(),
			Owner:    ch.GetOwner(),
		}
		if ref := ch.GetRef(); ref != nil {
			pc.ResourceType = ref.GetResourceType()
			pc.Namespace = ref.GetNamespace()
			pc.Name = ref.GetName()
		}
		pc.EndsKeep = protoToOwnerRefs(ch.GetEndsKeep())
		if v := ch.GetReplaces(); v != nil {
			pc.Replaces = &ServiceVersion{TemplateGeneration: v.GetTemplateGeneration(), UpdatedAt: v.GetUpdatedAt()}
		}
		out.Changes = append(out.Changes, pc)
	}
	return out
}

func actionToProto(action string) generated.Action {
	for n := range generated.Action_name {
		if a := generated.Action(n); actionString(a) == action {
			return a
		}
	}
	return generated.Action_ACTION_UNSPECIFIED
}

func actionString(a generated.Action) string {
	switch a {
	case generated.Action_ACTION_CREATE:
		return "create"
	case generated.Action_ACTION_UPDATE:
		return "update"
	case generated.Action_ACTION_PRUNE:
		return "prune"
	case generated.Action_ACTION_ADOPT:
		return "adopt"
	case generated.Action_ACTION_REFERENCE:
		return "reference"
	default:
		return "unknown"
	}
}
