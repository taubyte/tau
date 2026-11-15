package raftsql

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/samyfodil/musql/replication"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	sqlsyncv1 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v1/sqlsyncv1connect"
)

// musqlSync is the database's musql transport: anti-entropy with the other nodes
// running its service, on that service's protocol. It pushes nothing, since every
// commit already reaches them through the group's log.
type musqlSync struct {
	name     string
	protocol protocol.ID
	host     host.Host
	peers    service.Finder

	store atomic.Pointer[replication.Store]

	mu      sync.Mutex
	clients map[peer.ID]sqlsyncv1connect.SQLSyncServiceClient
}

var _ replication.Transport = (*musqlSync)(nil)

func (m *musqlSync) attach(_ context.Context, s *replication.Syncer) (replication.Transport, error) {
	m.store.Store(s.Store())
	return m, nil
}

// Mount answers the other nodes' anti-entropy on mux.
func (m *musqlSync) Mount(mux *http.ServeMux) {
	mux.Handle(sqlsyncv1connect.NewSQLSyncServiceHandler(syncHandler{m}, codec.Option()))
}

func (m *musqlSync) Peers() []replication.PeerID {
	var out []replication.PeerID
	for _, p := range m.peers.Find(m.protocol).Known() {
		if p != m.host.ID() {
			out = append(out, replication.PeerID(p.String()))
		}
	}
	return out
}

func (m *musqlSync) client(p replication.PeerID) (sqlsyncv1connect.SQLSyncServiceClient, error) {
	id, err := peer.Decode(string(p))
	if err != nil {
		return nil, fmt.Errorf("raftsql: %q is not a peer: %w", p, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.clients[id]; ok {
		return c, nil
	}
	conn, err := rpc.NewClient(m.host, id, m.protocol)
	if err != nil {
		return nil, err
	}
	c := sqlsyncv1connect.NewSQLSyncServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	m.clients[id] = c
	return c, nil
}

func (m *musqlSync) ExchangeVV(ctx context.Context, p replication.PeerID, vv replication.VersionVector) (replication.VersionVector, error) {
	c, err := m.client(p)
	if err != nil {
		return nil, err
	}
	res, err := c.ExchangeVV(ctx, connect.NewRequest(&sqlsyncv1.ExchangeVVRequest{Database: m.name, Vv: vvToPB(vv)}))
	if err != nil {
		return nil, err
	}
	return vvFromPB(res.Msg.GetVv()), nil
}

func (m *musqlSync) GetOps(ctx context.Context, p replication.PeerID, site string, fromSeq uint64, limit int) ([]replication.Op, error) {
	c, err := m.client(p)
	if err != nil {
		return nil, err
	}
	res, err := c.GetOps(ctx, connect.NewRequest(&sqlsyncv1.GetOpsRequest{Database: m.name, Site: site, FromSeq: fromSeq, Limit: uint32(limit)}))
	if err != nil {
		return nil, err
	}
	if res.Msg.GetPruned() {
		return nil, replication.ErrPruned
	}
	return opsFromPB(res.Msg.GetOps()), nil
}

func (m *musqlSync) ExchangeAcks(ctx context.Context, p replication.PeerID, acks replication.Acks) (replication.Acks, error) {
	c, err := m.client(p)
	if err != nil {
		return nil, err
	}
	res, err := c.ExchangeAcks(ctx, connect.NewRequest(&sqlsyncv1.ExchangeAcksRequest{Database: m.name, Acks: acksToPB(acks)}))
	if err != nil {
		return nil, err
	}
	return acksFromPB(res.Msg.GetAcks()), nil
}

func (m *musqlSync) GetSnapshot(ctx context.Context, p replication.PeerID, part int, cursor []byte) (replication.SnapshotPage, error) {
	c, err := m.client(p)
	if err != nil {
		return replication.SnapshotPage{}, err
	}
	res, err := c.GetSnapshot(ctx, connect.NewRequest(&sqlsyncv1.GetSnapshotRequest{Database: m.name, Part: uint32(part), Cursor: cursor}))
	if err != nil {
		return replication.SnapshotPage{}, err
	}
	return pageFromPB(res.Msg), nil
}

func (m *musqlSync) PushOp(context.Context, replication.PeerID, replication.Op) error { return nil }

// SubscribePush answers a closed stream: with nothing pushed, musql relies on its
// rounds of anti-entropy.
func (m *musqlSync) SubscribePush(context.Context) (<-chan replication.PeerOp, error) {
	ch := make(chan replication.PeerOp)
	close(ch)
	return ch, nil
}

var errNoDatabase = connect.NewError(connect.CodeNotFound, errors.New("raftsql: no such database here"))

// syncHandler answers another node's anti-entropy.
type syncHandler struct{ m *musqlSync }

var _ sqlsyncv1connect.SQLSyncServiceHandler = syncHandler{}

func (h syncHandler) storeFor(database string) (*replication.Store, error) {
	s := h.m.store.Load()
	if s == nil || database != h.m.name {
		return nil, errNoDatabase
	}
	return s, nil
}

func (h syncHandler) ExchangeVV(_ context.Context, req *connect.Request[sqlsyncv1.ExchangeVVRequest]) (*connect.Response[sqlsyncv1.ExchangeVVResponse], error) {
	s, err := h.storeFor(req.Msg.GetDatabase())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&sqlsyncv1.ExchangeVVResponse{Vv: vvToPB(s.LocalVV())}), nil
}

func (h syncHandler) GetOps(ctx context.Context, req *connect.Request[sqlsyncv1.GetOpsRequest]) (*connect.Response[sqlsyncv1.GetOpsResponse], error) {
	s, err := h.storeFor(req.Msg.GetDatabase())
	if err != nil {
		return nil, err
	}
	ops, err := s.OpsSince(ctx, req.Msg.GetSite(), req.Msg.GetFromSeq(), int(req.Msg.GetLimit()))
	if errors.Is(err, replication.ErrPruned) {
		return connect.NewResponse(&sqlsyncv1.GetOpsResponse{Pruned: true}), nil
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&sqlsyncv1.GetOpsResponse{Ops: opsToPB(ops)}), nil
}

func (h syncHandler) ExchangeAcks(_ context.Context, req *connect.Request[sqlsyncv1.ExchangeAcksRequest]) (*connect.Response[sqlsyncv1.ExchangeAcksResponse], error) {
	s, err := h.storeFor(req.Msg.GetDatabase())
	if err != nil {
		return nil, err
	}
	s.MergeAcks(acksFromPB(req.Msg.GetAcks()))
	return connect.NewResponse(&sqlsyncv1.ExchangeAcksResponse{Acks: acksToPB(s.Acks())}), nil
}

func (h syncHandler) GetSnapshot(ctx context.Context, req *connect.Request[sqlsyncv1.GetSnapshotRequest]) (*connect.Response[sqlsyncv1.GetSnapshotResponse], error) {
	s, err := h.storeFor(req.Msg.GetDatabase())
	if err != nil {
		return nil, err
	}
	page, err := s.SnapshotPage(ctx, int(req.Msg.GetPart()), req.Msg.GetCursor())
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(pageToPB(page)), nil
}

func vvToPB(vv replication.VersionVector) []*sqlsyncv1.VVEntry {
	out := make([]*sqlsyncv1.VVEntry, 0, len(vv))
	for site, seq := range vv {
		out = append(out, &sqlsyncv1.VVEntry{Site: site, Seq: seq})
	}
	return out
}

func vvFromPB(in []*sqlsyncv1.VVEntry) replication.VersionVector {
	out := make(replication.VersionVector, len(in))
	for _, e := range in {
		out[e.GetSite()] = e.GetSeq()
	}
	return out
}

func opsToPB(ops []replication.Op) []*sqlsyncv1.Op {
	out := make([]*sqlsyncv1.Op, 0, len(ops))
	for _, op := range ops {
		cells := make([]*sqlsyncv1.Cell, 0, len(op.Cells))
		for _, c := range op.Cells {
			cells = append(cells, &sqlsyncv1.Cell{Col: c.Col, Type: uint32(c.Type), Val: c.Val})
		}
		out = append(out, &sqlsyncv1.Op{Site: op.Site, Seq: op.Seq, Hlc: uint64(op.HLC), Tbl: op.Tbl, Pk: op.PK, Kind: uint32(op.Kind), Cells: cells})
	}
	return out
}

func opsFromPB(ops []*sqlsyncv1.Op) []replication.Op {
	out := make([]replication.Op, 0, len(ops))
	for _, op := range ops {
		cells := make([]replication.Cell, 0, len(op.GetCells()))
		for _, c := range op.GetCells() {
			cells = append(cells, replication.Cell{Col: c.GetCol(), Type: byte(c.GetType()), Val: c.GetVal()})
		}
		out = append(out, replication.Op{
			Site: op.GetSite(), Seq: op.GetSeq(), HLC: replication.HLC(op.GetHlc()), Tbl: op.GetTbl(),
			PK: op.GetPk(), Kind: replication.OpKind(op.GetKind()), Cells: cells,
		})
	}
	return out
}

func acksToPB(acks replication.Acks) []*sqlsyncv1.AckEntry {
	out := make([]*sqlsyncv1.AckEntry, 0, len(acks))
	for site, a := range acks {
		out = append(out, &sqlsyncv1.AckEntry{Site: site, Hlc: uint64(a.HLC), Vv: vvToPB(a.VV)})
	}
	return out
}

func acksFromPB(in []*sqlsyncv1.AckEntry) replication.Acks {
	out := make(replication.Acks, len(in))
	for _, e := range in {
		out[e.GetSite()] = replication.Ack{HLC: replication.HLC(e.GetHlc()), VV: vvFromPB(e.GetVv())}
	}
	return out
}

func pageToPB(p replication.SnapshotPage) *sqlsyncv1.GetSnapshotResponse {
	out := &sqlsyncv1.GetSnapshotResponse{Ops: opsToPB(p.Ops), Floors: vvToPB(p.Floors), Next: p.Next}
	for site, lo := range p.Ranges {
		out.Ranges = append(out.Ranges, &sqlsyncv1.RangeEntry{Site: site, Lo: lo})
	}
	for _, c := range p.Cells {
		out.Cells = append(out.Cells, &sqlsyncv1.ClockCell{Tbl: c.Tbl, Pk: c.PK, Col: c.Col, Hlc: uint64(c.HLC), Site: c.Site, Val: c.Val})
	}
	return out
}

func pageFromPB(p *sqlsyncv1.GetSnapshotResponse) replication.SnapshotPage {
	out := replication.SnapshotPage{Ops: opsFromPB(p.GetOps()), Floors: vvFromPB(p.GetFloors()), Next: p.GetNext()}
	if len(p.GetRanges()) > 0 {
		out.Ranges = make(map[string]uint64, len(p.GetRanges()))
		for _, r := range p.GetRanges() {
			out.Ranges[r.GetSite()] = r.GetLo()
		}
	}
	for _, c := range p.GetCells() {
		out.Cells = append(out.Cells, replication.ClockCell{Tbl: c.GetTbl(), PK: c.GetPk(), Col: c.GetCol(), HLC: replication.HLC(c.GetHlc()), Site: c.GetSite(), Val: c.GetVal()})
	}
	return out
}
