package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/store"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// unary calls a method with one answer over gRPC, and unaryHTTP as the
// dashboard does.
func (w *watchServer) unary(ctx context.Context, method string, req, answer proto.Message) error {
	return w.conn.Invoke(ctx, method, req, answer)
}

func (w *watchServer) unaryHTTP(ctx context.Context, method string, req, answer proto.Message) error {
	body, err := protojson.Marshal(req)
	if err != nil {
		return err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url+method, bytes.NewReader(body))
	if err != nil {
		return err
	}
	md, _ := metadata.FromOutgoingContext(ctx)
	r.Header.Set("Authorization", md.Get("authorization")[0])
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Connect-Protocol-Version", "1")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		return protojson.Unmarshal(data, answer)
	}
	var problem struct{ Code, Message string }
	code := codes.Unknown
	if err := json.Unmarshal(data, &problem); err != nil {
		return err
	}
	if err := code.UnmarshalJSON([]byte(strconv.Quote(strings.ToUpper(problem.Code)))); err != nil {
		return err
	}
	return status.Error(code, problem.Message)
}

// eventsOfEachKind has the same events in each namespace, and one of a node. Only
// the crashes may be read with the right to list instances.
func eventsOfEachKind(t *testing.T) events.EventLog {
	t.Helper()
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	eventLog, err := events.NewRecorder(db, log.NewTestLogger(), events.Options{})
	require.NoError(t, err)
	for _, namespace := range []string{"team-a", "team-b", "default"} {
		for _, e := range []types.Event{
			{Kind: "Instance", Level: types.EventLevelError, Reason: "InstanceCrashed"},
			{Kind: "Instance", Level: types.EventLevelWarn, Reason: "InitStepSkipped"},
			{Kind: "Service", Level: types.EventLevelError, Reason: "UpdateStalled"},
			{Kind: "Volume", Level: types.EventLevelError, Reason: "ProvisionFailed"},
		} {
			e.Namespace, e.Name, e.Service = namespace, "web", "web"
			require.NoError(t, eventLog.Emit(context.Background(), e))
		}
	}
	require.NoError(t, eventLog.Emit(context.Background(), types.Event{Kind: "Node", Name: "n", Level: types.EventLevelError, Reason: "UpgradeFailed"}))
	return eventLog
}

type unaryCall func(ctx context.Context, method string, req, answer proto.Message) error

func TestServer_WhoMayReadInstanceFailures(t *testing.T) {
	s := newWatchServer(t, WithEventLog(eventsOfEachKind(t)))
	const all = "team-a team-b default * all "
	for policy, tc := range map[string]struct {
		rules    []types.PolicyRule // none for a built-in policy
		failures string             // the namespaces allowed
		events   string             // those allowed for ListEvents
	}{
		"readonly":     {failures: all, events: all},
		"readwrite":    {failures: all, events: all},
		"cast":         {failures: all},
		"team-a-cast":  {rules: teamACast, failures: "team-a"},
		"team-a-read":  {rules: teamARead, failures: "team-a", events: "team-a"},
		"default-cast": {rules: []types.PolicyRule{rules("default", "instances", "get list watch")}, failures: "default"},

		"only-list":    {rules: []types.PolicyRule{rules("*", "instances", "list")}, failures: all},
		"only-get":     {rules: []types.PolicyRule{rules("*", "instances", "get watch")}},
		"no-instances": {rules: []types.PolicyRule{rules("*", "services", "*"), rules("*", "releases", "*"), rules("*", "events", "*")}},
	} {
		ctx := s.as(t, policy, tc.rules...)
		for transport, call := range map[string]unaryCall{"grpc": s.unary, "http": s.unaryHTTP} {
			for _, asked := range []string{"team-a", "team-b", "default", "", "*", "all"} {
				t.Run(policy+"/"+transport+"/"+asked, func(t *testing.T) {
					requireEventAccess(ctx, t, call, asked, tc.failures, tc.events)
				})
			}
		}
	}

	// A name must not be read more loosely than it was checked.
	ctx := s.as(t, "other-cast", rules("*", "instances", "list"))
	err := s.unary(ctx, generated.EventService_ListInstanceFailures_FullMethodName,
		&generated.ListInstanceFailuresRequest{Namespace: "team-a/Service"}, &generated.ListInstanceFailuresResponse{})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// requireEventAccess asks both calls for a namespace, and checks their answers
// against the namespaces allowed for each.
func requireEventAccess(ctx context.Context, t *testing.T, call unaryCall, asked, failures, all string) {
	t.Helper()
	meant := asked
	if asked == "" {
		meant = "*"
	}
	var got generated.ListInstanceFailuresResponse
	err := call(ctx, generated.EventService_ListInstanceFailures_FullMethodName,
		&generated.ListInstanceFailuresRequest{Namespace: asked}, &got)
	if slices.Contains(strings.Fields(failures), meant) {
		require.NoError(t, err)
		requireOnlyCrashes(t, asked, &got)
	} else {
		require.Equal(t, codes.PermissionDenied, status.Code(err), "%v", err)
		require.Empty(t, got.Events)
	}

	err = call(ctx, generated.EventService_ListEvents_FullMethodName,
		&generated.ListEventsRequest{Namespace: asked}, &generated.ListEventsResponse{})
	want := codes.PermissionDenied
	if slices.Contains(strings.Fields(all), meant) {
		want = codes.OK
	}
	require.Equal(t, want, status.Code(err), "ListEvents: %v", err)
}

func requireOnlyCrashes(t *testing.T, asked string, got *generated.ListInstanceFailuresResponse) {
	t.Helper()
	want := 1
	if store.IsAllNamespaces(asked) {
		want = 3
	}
	require.Len(t, got.Events, want)
	for _, ev := range got.Events {
		require.Equal(t, "InstanceCrashed", ev.Reason)
		if want == 1 {
			require.Equal(t, asked, ev.Namespace)
		}
	}
	require.Equal(t, got.Events[0].Seq, got.LastSeq)
}

// The rule for all methods of EventService must stay the one for ListEvents.
func TestMethodToAction_Events(t *testing.T) {
	for method, want := range map[string][2]string{
		"ListEvents":             {"*", "get"},
		"ListInstanceFailures":   {"instances", "list"},
		"ListInstanceFailuresOf": {"*", "get"},
		"ListInstance":           {"*", "get"},
		"SomethingNew":           {"*", "get"},
	} {
		resource, verb := methodToAction("/rune.api.EventService/" + method)
		require.Equal(t, want, [2]string{resource, verb}, method)
	}
}
