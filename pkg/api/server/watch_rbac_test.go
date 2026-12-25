package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/orchestrator"
	"github.com/runestack/rune/pkg/orchestrator/wiring"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/store/repos"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// streamingMethods lists the API's streaming methods.
func streamingMethods() []string {
	var out []string
	protoregistry.GlobalFiles.RangeFilesByPackage("rune.api", func(f protoreflect.FileDescriptor) bool {
		for i := 0; i < f.Services().Len(); i++ {
			svc := f.Services().Get(i)
			for j := 0; j < svc.Methods().Len(); j++ {
				if m := svc.Methods().Get(j); m.IsStreamingServer() || m.IsStreamingClient() {
					out = append(out, "/"+string(svc.FullName())+"/"+string(m.Name()))
				}
			}
		}
		return true
	})
	return out
}

// Everywhere else a right to one namespace must not open a stream. Exec would
// run commands with it, so adding to this list is a decision about access.
func TestStreams_OnlyTheseCheckTheRequestsNamespace(t *testing.T) {
	s := newWatchServer(t)
	ctx := s.as(t, "team-a-everything", types.PolicyRule{Resource: "*", Verbs: []string{"*"}, Namespace: "team-a"})
	served := s.srv.grpcServer.GetServiceInfo()
	var scoped, refused []string
	for _, method := range streamingMethods() {
		if checksRequestNamespace(method) {
			scoped = append(scoped, method)
			continue
		}
		if _, ok := served[strings.Split(method, "/")[1]]; !ok {
			continue
		}
		_, err := firstAnswer(s.grpc, ctx, method, &generated.WatchServicesResponse{}, &generated.WatchServicesRequest{Namespace: "team-a"})
		require.Equal(t, codes.PermissionDenied, status.Code(err), "%s: %v", method, err)
		refused = append(refused, method)
	}
	require.ElementsMatch(t, []string{"/rune.api.ServiceService/WatchServices", "/rune.api.ServiceService/WatchScaling"}, scoped)
	require.Contains(t, refused, "/rune.api.ExecService/StreamExec")
}

func rules(namespace, resource, verbs string) types.PolicyRule {
	return types.PolicyRule{Resource: resource, Verbs: strings.Fields(verbs), Namespace: namespace}
}

// What `rune admin service create -n team-a` stores for -p cast and -p read.
var (
	teamACast = []types.PolicyRule{rules("team-a", "services", "get list create update scale"),
		rules("team-a", "instances", "get list watch"), rules("", "namespaces", "get list create")}
	teamARead = []types.PolicyRule{rules("team-a", "*", "get list watch")}
)

const everywhere = "team-a team-b default * all"

func TestServer_WhoMayWatchServices(t *testing.T) {
	s := newWatchServer(t)
	for policy, tc := range map[string]struct {
		rules          []types.PolicyRule // none for a built-in policy
		watch, scaling string             // the namespaces allowed
	}{
		"readonly":    {watch: everywhere, scaling: everywhere},
		"readwrite":   {watch: everywhere, scaling: everywhere},
		"cast":        {scaling: everywhere},
		"team-a-cast": {rules: teamACast, scaling: "team-a"},
		"team-a-read": {rules: teamARead, watch: "team-a", scaling: "team-a"},

		"default-read":  {rules: []types.PolicyRule{rules("default", "*", "get list watch")}, watch: "default", scaling: "default"},
		"only-get":      {rules: []types.PolicyRule{rules("*", "services", "get")}, scaling: everywhere},
		"only-list":     {rules: []types.PolicyRule{rules("*", "services", "list")}},
		"only-watch":    {rules: []types.PolicyRule{rules("*", "services", "watch")}, watch: everywhere},
		"only-scale":    {rules: []types.PolicyRule{rules("*", "services", "scale")}},
		"only-delete":   {rules: []types.PolicyRule{rules("*", "services", "delete")}},
		"only-instance": {rules: []types.PolicyRule{rules("*", "instances", "*")}},
	} {
		ctx := s.as(t, policy, tc.rules...)
		for transport, call := range map[string]streamCall{"grpc": s.grpc, "http": s.http} {
			for _, asked := range []string{"team-a", "team-b", "", "default", "*", "all"} {
				t.Run(policy+"/"+transport+"/"+asked, func(t *testing.T) {
					t.Parallel()
					s.requireWatches(ctx, t, call, asked, tc.watch, tc.scaling)
				})
			}
		}
	}
}

// requireWatches asks both watches for a namespace, and checks their answers
// against the namespaces allowed for each.
func (s *watchServer) requireWatches(ctx context.Context, t *testing.T, call streamCall, asked, watch, scaling string) {
	t.Helper()
	meant := types.NS(asked)
	event := &generated.WatchServicesResponse{}
	got, err := firstAnswer(call, ctx, generated.ServiceService_WatchServices_FullMethodName, event,
		&generated.WatchServicesRequest{Namespace: asked})
	if requireAnswer(t, watch, meant, got, err) && !store.IsAllNamespaces(meant) {
		require.Equal(t, meant, event.Service.Namespace)
	}

	progress := &generated.ScalingStatusResponse{}
	got, err = firstAnswer(call, ctx, generated.ServiceService_WatchScaling_FullMethodName, progress,
		&generated.WatchScalingRequest{Namespace: asked, ServiceName: "web", TargetScale: 1})
	if store.IsAllNamespaces(meant) && scaling == everywhere {
		require.Equal(t, codes.NotFound, status.Code(err), "a service is in one namespace: %v", err)
		return
	}
	if requireAnswer(t, scaling, meant, got, err) {
		require.Equal(t, s.scale[meant], progress.CurrentScale)
	}
}

// requireAnswer checks that there is an answer if namespace is in allowed, and
// otherwise nothing but a refusal.
func requireAnswer(t *testing.T, allowed, namespace string, got bool, err error) bool {
	t.Helper()
	for _, ns := range strings.Fields(allowed) {
		if ns == namespace {
			require.NoError(t, err)
			require.True(t, got)
			return true
		}
	}
	require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
	require.False(t, got)
	return false
}

// The check must not read a name more loosely than the store does.
func TestServer_WatchNeedsTheExactNamespace(t *testing.T) {
	s := newWatchServer(t)
	ctx := s.as(t, "team-a-read", teamARead...)
	for transport, call := range map[string]streamCall{"grpc": s.grpc, "http": s.http} {
		for _, asked := range []string{"Team-A", " team-a", "team-a ", "team-a/"} {
			t.Run(transport+"/"+asked, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				s.requireWatches(ctx, t, call, asked, "team-a", "team-a")
			})
		}
	}
}

// What happens later in another namespace must not be seen either.
func TestServer_WatchServicesStaysInItsNamespace(t *testing.T) {
	s := newWatchServer(t)
	ctx := s.as(t, "team-a-read", teamARead...)
	for transport, call := range map[string]streamCall{"grpc": s.grpc, "http": s.http} {
		t.Run(transport, func(t *testing.T) {
			event, late := &generated.WatchServicesResponse{}, "late-"+transport
			var seen []string
			err := call(ctx, generated.ServiceService_WatchServices_FullMethodName, event, func() bool {
				if len(seen) == 0 {
					for _, ns := range []string{"team-b", "default", "team-a"} { // team-a's is the last
						s.add(t, ns, late, 1)
					}
				}
				require.Equal(t, "team-a", event.Service.Namespace)
				seen = append(seen, event.Service.Name)
				return event.Service.Name != late
			}, &generated.WatchServicesRequest{Namespace: "team-a"})
			require.NoError(t, err)
			require.Greater(t, len(seen), 1)
		})
	}
}

// A second request on the stream must not reach a namespace the first could not.
func TestServer_WatchChecksEveryRequest(t *testing.T) {
	s := newWatchServer(t)
	ctx := s.as(t, "team-a-read", teamARead...)
	for transport, call := range map[string]streamCall{"grpc": s.grpc, "http": s.http} {
		for _, order := range [][]string{{"team-a", "team-b"}, {"team-b", "team-a"}} {
			t.Run(transport+"/"+strings.Join(order, " then "), func(t *testing.T) {
				event := &generated.WatchServicesResponse{}
				got, err := firstAnswer(call, ctx, generated.ServiceService_WatchServices_FullMethodName, event,
					&generated.WatchServicesRequest{Namespace: order[0]}, &generated.WatchServicesRequest{Namespace: order[1]})
				if got {
					require.Equal(t, "team-a", event.Service.Namespace)
				} else {
					require.Error(t, err)
				}
			})
		}
	}

	incoming := []string{"team-a", "", "team-b"}
	var checked []string
	stream := &namespaceCheckedStream{ServerStream: &queuedStream{namespaces: incoming}, check: func(namespace string) error {
		checked = append(checked, namespace)
		return nil
	}}
	for range incoming {
		req := &generated.WatchServicesRequest{}
		require.NoError(t, stream.RecvMsg(req))
		require.Equal(t, checked[len(checked)-1], req.Namespace, "the handler reads what was checked")
	}
	require.Equal(t, []string{"team-a", "default", "team-b"}, checked)
	require.Equal(t, codes.Internal, status.Code(stream.RecvMsg(&generated.ListServicesRequest{})))
}

type queuedStream struct {
	grpc.ServerStream
	namespaces []string
}

func (q *queuedStream) RecvMsg(m interface{}) error {
	if req, ok := m.(*generated.WatchServicesRequest); ok {
		req.Namespace, q.namespaces = q.namespaces[0], q.namespaces[1:]
	}
	return nil
}

// watchServer is a real server, over gRPC and over the dashboard's HTTP port,
// with a service "web" in three namespaces.
type watchServer struct {
	srv   *APIServer
	st    store.Store
	orch  *storedServices
	conn  *grpc.ClientConn
	url   string
	scale map[string]int32
}

// storedServices lists and watches services in the store, like the real
// orchestrator.
type storedServices struct {
	*orchestrator.FakeOrchestrator
	st store.Store
}

func (o *storedServices) WatchServices(ctx context.Context, namespace string) (<-chan store.WatchEvent, error) {
	return o.st.Watch(ctx, types.ResourceTypeService, namespace)
}

func (o *storedServices) ListServices(ctx context.Context, namespace string) ([]*types.Service, error) {
	var services []*types.Service
	return services, o.st.List(ctx, types.ResourceTypeService, namespace, &services)
}

func newWatchServer(t *testing.T, opts ...Option) *watchServer {
	t.Helper()
	ctx := context.Background()
	st := store.NewBadgerStore(log.NewTestLogger())
	require.NoError(t, st.Open(t.TempDir()))
	require.NoError(t, SeedBuiltinPolicies(ctx, st))
	require.NoError(t, repos.NewPolicyRepo(st).Create(ctx, &types.Policy{Name: "dashboard",
		Rules: []types.PolicyRule{{Resource: "ui", Verbs: []string{"access"}}}}))

	w := &watchServer{st: st, orch: &storedServices{orchestrator.NewFakeOrchestrator(), st},
		scale: map[string]int32{"team-a": 1, "team-b": 2, "default": 3}}
	addrs := make([]string, 2)
	for i := range addrs {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addrs[i] = lis.Addr().String()
		require.NoError(t, lis.Close())
	}
	var err error
	w.srv, err = New(append(opts, WithAuth(nil), WithStore(st), WithLogger(log.NewTestLogger()), WithGRPCAddr(addrs[0]),
		WithHTTPAddr(addrs[1]), WithUI(UIOptions{Enabled: true}), WithOrchestrator(w.orch))...)
	require.NoError(t, err)
	require.NoError(t, w.srv.Start(wiring.Node{}))
	t.Cleanup(func() { _ = w.srv.Stop(); _ = st.Close() })
	w.conn, err = grpc.NewClient(addrs[0], grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.conn.Close() })
	w.url = "http://" + addrs[1] + "/grpc"
	for ns, scale := range w.scale {
		w.add(t, ns, "web", int(scale))
	}
	return w
}

func (w *watchServer) add(t *testing.T, namespace, name string, scale int) {
	t.Helper()
	svc := &types.Service{ID: namespace + "-" + name, Name: name, Namespace: namespace, Scale: scale}
	w.orch.AddService(svc)
	require.NoError(t, w.st.Create(context.Background(), types.ResourceTypeService, namespace, name, svc))
}

// as returns a context with the token of a new user, who has the policy, and
// may use the dashboard's HTTP port. The policy is stored if it has rules.
func (w *watchServer) as(t *testing.T, policy string, rules ...types.PolicyRule) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	if len(rules) > 0 {
		require.NoError(t, repos.NewPolicyRepo(w.st).Create(ctx, &types.Policy{Name: policy, Rules: rules}))
	}
	require.NoError(t, w.st.Create(ctx, types.ResourceTypeUser, "system", policy,
		&types.User{Name: policy, ID: policy, Policies: []string{policy, "dashboard"}}))
	_, token, err := repos.NewTokenRepo(w.st).IssueStatic(ctx, policy, policy, "user", "", 0)
	require.NoError(t, err)
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

// streamCall sends the requests and reads each answer into answer, until next
// returns false or the stream ends.
type streamCall func(ctx context.Context, method string, answer proto.Message, next func() bool, requests ...proto.Message) error

func firstAnswer(call streamCall, ctx context.Context, method string, answer proto.Message, requests ...proto.Message) (got bool, err error) {
	err = call(ctx, method, answer, func() bool { got = true; return false }, requests...)
	return got, err
}

func (w *watchServer) grpc(ctx context.Context, method string, answer proto.Message, next func() bool, requests ...proto.Message) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// ClientStreams, so that it can send more than one request.
	stream, err := w.conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method)
	if err != nil {
		return err
	}
	for _, req := range requests {
		if err := stream.SendMsg(req); err != nil && err != io.EOF { // EOF: RecvMsg has the reason
			return err
		}
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	for {
		if err := stream.RecvMsg(answer); err != nil || !next() {
			return err
		}
	}
}

// http speaks Connect with JSON, as the dashboard does: each message has a
// flag byte and its length before it, and the last one says how it ended.
func (w *watchServer) http(ctx context.Context, method string, answer proto.Message, next func() bool, requests ...proto.Message) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var body bytes.Buffer
	for _, req := range requests {
		data, err := protojson.Marshal(req)
		if err != nil {
			return err
		}
		body.WriteByte(0)
		_ = binary.Write(&body, binary.BigEndian, uint32(len(data)))
		body.Write(data)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url+method, &body)
	if err != nil {
		return err
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	req.Header.Set("Authorization", md.Get("authorization")[0])
	req.Header.Set("Content-Type", "application/connect+json")
	req.Header.Set("Connect-Protocol-Version", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	for {
		var head [5]byte
		if _, err := io.ReadFull(resp.Body, head[:]); err != nil {
			return err
		}
		data := make([]byte, binary.BigEndian.Uint32(head[1:]))
		if _, err := io.ReadFull(resp.Body, data); err != nil {
			return err
		}
		if head[0]&2 != 0 {
			return connectEnd(data)
		}
		if err := protojson.Unmarshal(data, answer); err != nil || !next() {
			return err
		}
	}
}

func connectEnd(data []byte) error {
	var end struct {
		Error *struct{ Code, Message string }
	}
	if err := json.Unmarshal(data, &end); err != nil || end.Error == nil {
		return err
	}
	code := codes.Unknown
	if err := code.UnmarshalJSON([]byte(strconv.Quote(strings.ToUpper(end.Error.Code)))); err != nil {
		return err
	}
	return status.Error(code, end.Error.Message)
}
