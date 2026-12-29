package client

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitivesv1 "github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1/primitivesv1connect"
)

// answeringService answers every call as a service that holds what it is asked for,
// keeping what each call carried and the hops it said it had come.
type answeringService struct {
	primitivesv1connect.UnimplementedPrimitivesServiceHandler

	mu    sync.Mutex
	asked []string
	hops  []string
	err   error
}

func (a *answeringService) took(what string, h http.Header) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = append(a.asked, what)
	a.hops = append(a.hops, h.Get(HopHeader))
	return Wire(a.err)
}

func (a *answeringService) QueueClaim(_ context.Context, req *connect.Request[primitivesv1.QueueClaimRequest]) (*connect.Response[primitivesv1.Deliveries], error) {
	if err := a.took("claim "+strconv.Itoa(int(req.Msg.GetMax())), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.Deliveries{Deliveries: []*primitivesv1.Delivery{
		{Id: "job-1", Run: 4, Data: []byte("work"), Attempt: 2, Deadline: time.Unix(5, 0).UnixNano(), Token: "t", Horizon: time.Unix(9, 0).UnixNano()},
	}}), nil
}

func (a *answeringService) QueueSend(_ context.Context, req *connect.Request[primitivesv1.QueueSendRequest]) (*connect.Response[primitivesv1.Empty], error) {
	sending := SendingFrom(req.Msg)
	said := "send " + sending.ID + " " + string(sending.Data)
	if sending.Start {
		said = "start " + sending.ID + " " + string(sending.Data)
	}
	if sending.Run != 0 {
		said += " run " + strconv.FormatUint(sending.Run, 10)
	}
	if !sending.Horizon.IsZero() {
		said += " until " + strconv.FormatInt(sending.Horizon.Unix(), 10)
	}
	if err := a.took(said, req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

func (a *answeringService) LogAppend(_ context.Context, req *connect.Request[primitivesv1.LogAppendRequest]) (*connect.Response[primitivesv1.LogCursor], error) {
	if err := a.took("append "+req.Msg.GetId()+" "+string(req.Msg.GetData()), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.LogCursor{Cursor: "c1"}), nil
}

func (a *answeringService) LogRead(_ context.Context, req *connect.Request[primitivesv1.LogReadRequest]) (*connect.Response[primitivesv1.LogRecords], error) {
	if err := a.took("read "+req.Msg.GetAfter(), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.LogRecords{Records: []*primitivesv1.LogRecord{
		{Cursor: "c1", At: 7, Data: []byte("created")},
	}}), nil
}

func (a *answeringService) CacheGet(_ context.Context, req *connect.Request[primitivesv1.CacheKey]) (*connect.Response[primitivesv1.CacheValue], error) {
	if err := a.took("get "+req.Msg.GetKey(), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.CacheValue{Value: []byte("v")}), nil
}

func (a *answeringService) CachePut(_ context.Context, req *connect.Request[primitivesv1.CachePutRequest]) (*connect.Response[primitivesv1.Empty], error) {
	if err := a.took("put "+req.Msg.GetKey()+"="+string(req.Msg.GetValue()), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

func (a *answeringService) CacheDelete(_ context.Context, req *connect.Request[primitivesv1.CacheKey]) (*connect.Response[primitivesv1.Empty], error) {
	if err := a.took("delete "+req.Msg.GetKey(), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

func (a *answeringService) CacheList(_ context.Context, req *connect.Request[primitivesv1.CacheListRequest]) (*connect.Response[primitivesv1.CacheKeys], error) {
	if err := a.took("list "+req.Msg.GetPrefix(), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.CacheKeys{Keys: []string{"k"}}), nil
}

func (a *answeringService) CronTask(_ context.Context, req *connect.Request[primitivesv1.CronTaskRequest]) (*connect.Response[primitivesv1.Empty], error) {
	if err := a.took("cron "+strconv.FormatInt(req.Msg.GetSince(), 10)+".."+strconv.FormatInt(req.Msg.GetUpto(), 10), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

func TestEveryCallCarriesWhatItWasHandedAndItsHops(t *testing.T) {
	svc := &answeringService{}
	client := serving(t, svc)
	ctx := WithHops(t.Context(), 1)
	grant := grantFor("QmThing")

	claimed, err := client.Claim(ctx, grant, 3)
	require.NoError(t, err)
	require.Equal(t, []Delivery{{ID: "job-1", Run: 4, Data: []byte("work"), Attempt: 2, Deadline: time.Unix(5, 0), Token: "t", Horizon: time.Unix(9, 0)}}, claimed)

	require.NoError(t, client.Send(ctx, grant, "job-2", []byte("more")))
	require.NoError(t, client.HandOn(ctx, grant, claimed[0], []byte("next")))
	require.NoError(t, client.Start(ctx, grant, "order-1", []byte("an order")))

	cursor, err := client.Append(ctx, grant, "record-1", []byte("created"))
	require.NoError(t, err)
	require.Equal(t, "c1", cursor)

	records, err := client.Read(ctx, grant, "c0", 10)
	require.NoError(t, err)
	require.Equal(t, []wasmtier.Record{{Cursor: "c1", At: 7, Data: []byte("created")}}, records)

	value, err := client.CacheGet(ctx, grant, "k")
	require.NoError(t, err)
	require.Equal(t, []byte("v"), value)
	require.NoError(t, client.CachePut(ctx, grant, "k", []byte("v")))
	require.NoError(t, client.CacheDelete(ctx, grant, "k"))
	keys, err := client.CacheList(ctx, grant, "p")
	require.NoError(t, err)
	require.Equal(t, []string{"k"}, keys)

	require.NoError(t, client.CronTask(ctx, time.Unix(10, 0), time.Unix(70, 0)))

	require.Equal(t, []string{
		"claim 3", "send job-2 more", "send job-1 next run 4 until 9", "start order-1 an order", "append record-1 created", "read c0",
		"get k", "put k=v", "delete k", "list p", "cron 10..70",
	}, svc.asked)
	// A read is not a write and is never sent on, so it says nothing of its route.
	require.Equal(t, []string{"2", "2", "2", "2", "2", "", "2", "2", "2", "2", "2"}, svc.hops)
}

func TestAHandOnNamingNothingIsRefusedBeforeItIsSent(t *testing.T) {
	svc := &answeringService{}
	client := serving(t, svc)
	from := Delivery{ID: "job-1", Run: 4, Horizon: time.Unix(9, 0)}
	require.ErrorIs(t, client.HandOn(t.Context(), invoke.Grant{Handle: "p//id"}, from, nil), ErrNoEnvironment)
	require.ErrorIs(t, client.Start(t.Context(), invoke.Grant{Handle: "p//id"}, "job-1", nil), ErrNoEnvironment)
	require.Empty(t, svc.asked)
}

func TestARefusedCallIsTheRefusalAndNothingElse(t *testing.T) {
	client := serving(t, &answeringService{err: ErrTooLarge})
	ctx := t.Context()
	grant := grantFor("QmThing")

	_, err := client.Claim(ctx, grant, 1)
	require.ErrorIs(t, err, ErrTooLarge)
	_, err = client.Read(ctx, grant, "", 1)
	require.ErrorIs(t, err, ErrTooLarge)

	// A cache's value too large is the cache's own arm, on every cache call.
	_, err = client.CacheGet(ctx, grant, "k")
	require.ErrorIs(t, err, wasmtier.ErrTooLarge)
	require.ErrorIs(t, client.CachePut(ctx, grant, "k", nil), wasmtier.ErrTooLarge)
	require.ErrorIs(t, client.CacheDelete(ctx, grant, "k"), wasmtier.ErrTooLarge)
	_, err = client.CacheList(ctx, grant, "")
	require.ErrorIs(t, err, wasmtier.ErrTooLarge)

	// A tasking keeps the name and carries no guest's arm.
	err = client.CronTask(ctx, time.Unix(0, 0), time.Unix(60, 0))
	require.ErrorIs(t, err, ErrTooLarge)
	require.NotErrorIs(t, err, wasmtier.ErrRecordTooLarge)
}

func TestACacheCallNamingNothingIsRefusedBeforeItIsSent(t *testing.T) {
	svc := &answeringService{}
	client := serving(t, svc)
	ctx := t.Context()
	bad := grantFor("")

	_, err := client.CacheGet(ctx, bad, "k")
	require.ErrorIs(t, err, ErrNoID)
	require.ErrorIs(t, client.CachePut(ctx, bad, "k", nil), ErrNoID)
	require.ErrorIs(t, client.CacheDelete(ctx, bad, "k"), ErrNoID)
	_, err = client.CacheList(ctx, bad, "")
	require.ErrorIs(t, err, ErrNoID)

	require.ErrorIs(t, Valid(&primitivesv1.Ref{Environment: "prod", Id: "x"}), ErrNoProject)
	require.ErrorIs(t, Valid(&primitivesv1.Ref{Project: "p", Environment: "prod", Id: "x", Instance: "a/b"}), ErrNoID)
	require.Empty(t, svc.asked)
}

func TestATierRefusalCarriesItsArm(t *testing.T) {
	require.NoError(t, TierError(nil))
	require.ErrorIs(t, TierError(ErrBadCursor), wasmtier.ErrBadCursor)
	require.NoError(t, CacheArm(nil))
	require.ErrorIs(t, CacheArm(TierError(ErrTooLarge)), wasmtier.ErrTooLarge)
	require.Equal(t, 0, HopsOf(context.Background()))
}
