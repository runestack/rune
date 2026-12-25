package service

import (
	"context"
	"fmt"
	"testing"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/runestack/rune/pkg/api/generated"
	"github.com/runestack/rune/pkg/events"
	"github.com/runestack/rune/pkg/log"
	"github.com/runestack/rune/pkg/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestListEvents_OfANamespace(t *testing.T) {
	ctx := context.Background()
	db, err := badger.Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	rec, err := events.NewRecorder(db, log.GetDefaultLogger(), events.Options{})
	require.NoError(t, err)
	emit := func(namespace string, n int) {
		for i := range n {
			require.NoError(t, rec.Emit(ctx, types.Event{Namespace: namespace, Kind: "Service", Name: "api", Reason: "R", Message: fmt.Sprint(i)}))
		}
	}
	svc := NewEventService(rec, log.GetDefaultLogger())
	list := func(req *generated.ListEventsRequest) (first, last int64, n int, read *int64) {
		resp, err := svc.ListEvents(ctx, req)
		require.NoError(t, err)
		if n = len(resp.Events); n > 0 {
			first, last = resp.Events[0].Seq, resp.Events[n-1].Seq
		}
		return first, last, n, resp.LastSeq
	}

	// Present without any events too: that tells it from an older server.
	_, _, n, read := list(&generated.ListEventsRequest{Namespace: "prod"})
	assert.Zero(t, n)
	assert.Equal(t, proto.Int64(0), read)

	emit("quiet", 1)
	emit("prod", 1500)

	first, last, n, read := list(&generated.ListEventsRequest{Namespace: "prod"})
	assert.Equal(t, []int64{1501, 1482, 20}, []int64{first, last, int64(n)}, "the newest first")
	assert.Equal(t, proto.Int64(1501), read)
	first, _, n, _ = list(&generated.ListEventsRequest{Namespace: "quiet", Limit: 50})
	assert.Equal(t, []int64{1, 1}, []int64{first, int64(n)}, "a busy namespace doesn't hide those of another")
	_, _, n, _ = list(&generated.ListEventsRequest{Limit: 1 << 30})
	assert.Equal(t, maxEventLimit, n)

	first, last, n, read = list(&generated.ListEventsRequest{Namespace: "prod", AfterSeq: proto.Int64(0), Limit: 1 << 30})
	assert.Equal(t, []int64{2, 1001, 1000}, []int64{first, last, int64(n)}, "0 is a number too: from the oldest on")
	first, last, _, read = list(&generated.ListEventsRequest{Namespace: "prod", AfterSeq: read, Limit: 1000})
	assert.Equal(t, []int64{1002, 1501, 1501}, []int64{first, last, *read})

	_, _, n, read = list(&generated.ListEventsRequest{Namespace: "prod", For: "service/api"})
	assert.Equal(t, 20, n)
	assert.Nil(t, read)
	_, err = svc.ListEvents(ctx, &generated.ListEventsRequest{Namespace: "prod/Service"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	_, err = svc.ListEvents(ctx, &generated.ListEventsRequest{For: "service/api", AfterSeq: proto.Int64(0)})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

// An exit code of 0 must not look like an unknown one.
func TestProtoEvents_WhyAnInstanceEnded(t *testing.T) {
	zero := int32(0)
	out := protoEvents([]types.Event{
		{Service: "api", TemplateGeneration: 7, ExitCode: &zero},
		{Service: "api"},
	})
	require.Len(t, out, 2)
	assert.Equal(t, "api", out[0].GetService())
	assert.Equal(t, int64(7), out[0].GetTemplateGeneration())
	require.NotNil(t, out[0].ExitCode)
	assert.Zero(t, *out[0].ExitCode)
	assert.Nil(t, out[1].ExitCode)
}
