package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/samyfodil/musql/replication"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	sqlsyncv2 "github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/sqlsync/v2/sqlsyncv2connect"
	"github.com/taubyte/tau/pkg/raft"
)

// auth's two databases (D95): each is its raft group's namespace and the name its
// copies sync under.
const (
	OrgsDatabase  = "auth-orgs"
	UsersDatabase = "auth-users"
)

// proposeTimeout is how long a commit waits for the group: musql proposes without
// a deadline.
const proposeTimeout = 10 * time.Second

// authDB is one of auth's own musql databases, in Leader mode on a raft group of
// auth's nodes (D87, D91): the group's leader writes it, every commit goes through
// the group's log, and every node applies the log. musql's anti-entropy runs
// between auth nodes on auth's own protocol, which heals a split group and catches
// up a member restored from a snapshot (D93).
type authDB struct {
	db     *sql.DB
	group  raft.Cluster
	quorum *quorum
}

func (a *authDB) Close() error {
	return errors.Join(a.group.Close(), a.db.Close())
}

// openDB opens the database called name under root, its group on groups, its
// copies synced through sync.
func openDB(ctx context.Context, root, name string, groups raft.Groups, sync *musqlSync) (*authDB, error) {
	if root == "" {
		return nil, fmt.Errorf("auth: its node has no root to keep %s in", name)
	}
	dir := filepath.Join(root, "auth")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("auth: making the directory of %s: %w", name, err)
	}
	q := newQuorum()
	db, err := replication.Open(ctx, filepath.Join(dir, name+".db"), replication.Leader(q.writes, q.musql), replication.WithTransport(sync.transport(name)))
	if err != nil {
		return nil, fmt.Errorf("auth: opening %s: %w", name, err)
	}
	// The group opens after the database: its log replays into it.
	group, err := groups.Group(name, raft.WithEntries(q))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("auth: opening the group of %s: %w", name, err), db.Close())
	}
	q.cluster = group
	return &authDB{db: db, group: group, quorum: q}, nil
}

// quorum is a database's side of its group: the group's Entries, handing
// every committed entry to musql's Quorum, and musql's answer, at every commit, to
// whether this node writes.
type quorum struct {
	musql   *replication.Quorum
	cluster raft.Cluster

	// need is what the snapshot this member was restored from had applied, which
	// the database must hold before this member writes; nil when it was restored
	// from none.
	need atomic.Pointer[replication.VersionVector]
}

var _ raft.Entries = (*quorum)(nil)

func newQuorum() *quorum {
	q := &quorum{}
	q.musql = replication.NewQuorum(q.propose)
	return q
}

func (q *quorum) propose(_ context.Context, entry []byte) error {
	return q.cluster.Propose(entry, proposeTimeout)
}

// writes is asked with the committing transaction's write lock held, so it never
// waits on the log: an entry it waited for could not apply under that lock.
// Settled says without waiting what a barrier would.
func (q *quorum) writes() bool {
	if !q.cluster.Settled() {
		return false
	}
	need := q.need.Load()
	return need == nil || q.musql.Covers(*need)
}

func (q *quorum) Apply(ctx context.Context, entry []byte) error {
	return q.musql.Apply(ctx, entry)
}

func (q *quorum) Mark() ([]byte, error) {
	return (&authv2.FrontierRow{Sites: q.musql.Frontier()}).MarshalVT()
}

func (q *quorum) Restored(mark []byte) error {
	var row authv2.FrontierRow
	if err := codec.Decode(mark, &row); err != nil {
		return err
	}
	need := replication.VersionVector(row.GetSites())
	q.need.Store(&need)
	return nil
}

// musqlSync is auth's databases' musql transport: anti-entropy with the other auth
// nodes, on auth's protocol, one service answering for every database. It pushes
// nothing, since every commit already reaches them through the group's log.
type musqlSync struct {
	host  host.Host
	peers service.Finder

	mu      sync.Mutex
	stores  map[string]*replication.Store
	clients map[peer.ID]sqlsyncv2connect.SQLSyncServiceClient
}

func newMusqlSync(h host.Host, peers service.Finder) *musqlSync {
	return &musqlSync{host: h, peers: peers, stores: map[string]*replication.Store{}, clients: map[peer.ID]sqlsyncv2connect.SQLSyncServiceClient{}}
}

// transport is the database called name's: its store answers the other nodes, and
// what it asks them names it.
func (m *musqlSync) transport(name string) func(context.Context, *replication.Syncer) (replication.Transport, error) {
	return func(_ context.Context, s *replication.Syncer) (replication.Transport, error) {
		m.mu.Lock()
		m.stores[name] = s.Store()
		m.mu.Unlock()
		return dbSync{m: m, name: name}, nil
	}
}

func (m *musqlSync) store(name string) (*replication.Store, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.stores[name]
	return s, ok
}

// dbSync is one database's replication.Transport.
type dbSync struct {
	m    *musqlSync
	name string
}

var _ replication.Transport = dbSync{}

// Mount answers the other auth nodes' anti-entropy on mux.
func (m *musqlSync) Mount(mux *http.ServeMux) {
	mux.Handle(sqlsyncv2connect.NewSQLSyncServiceHandler(syncHandler{m}, codec.Option()))
}

func (d dbSync) Peers() []replication.PeerID {
	m := d.m
	var out []replication.PeerID
	for _, p := range m.peers.Find(Protocol).Known() {
		if p != m.host.ID() {
			out = append(out, replication.PeerID(p.String()))
		}
	}
	return out
}

func (m *musqlSync) client(p replication.PeerID) (sqlsyncv2connect.SQLSyncServiceClient, error) {
	id, err := peer.Decode(string(p))
	if err != nil {
		return nil, fmt.Errorf("auth: %q is not a peer: %w", p, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if c, ok := m.clients[id]; ok {
		return c, nil
	}
	conn, err := rpc.NewClient(m.host, id, Protocol)
	if err != nil {
		return nil, err
	}
	c := sqlsyncv2connect.NewSQLSyncServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	m.clients[id] = c
	return c, nil
}

func (d dbSync) ExchangeVV(ctx context.Context, p replication.PeerID, vv replication.VersionVector) (replication.VersionVector, error) {
	c, err := d.m.client(p)
	if err != nil {
		return nil, err
	}
	res, err := c.ExchangeVV(ctx, connect.NewRequest(&sqlsyncv2.ExchangeVVRequest{Database: d.name, Vv: vvToPB(vv)}))
	if err != nil {
		return nil, err
	}
	return vvFromPB(res.Msg.GetVv()), nil
}

func (d dbSync) GetOps(ctx context.Context, p replication.PeerID, site string, fromSeq uint64, limit int) ([]replication.Op, error) {
	c, err := d.m.client(p)
	if err != nil {
		return nil, err
	}
	res, err := c.GetOps(ctx, connect.NewRequest(&sqlsyncv2.GetOpsRequest{Database: d.name, Site: site, FromSeq: fromSeq, Limit: uint32(limit)}))
	if err != nil {
		return nil, err
	}
	if res.Msg.GetPruned() {
		return nil, replication.ErrPruned
	}
	return opsFromPB(res.Msg.GetOps()), nil
}

func (d dbSync) ExchangeAcks(ctx context.Context, p replication.PeerID, acks replication.Acks) (replication.Acks, error) {
	c, err := d.m.client(p)
	if err != nil {
		return nil, err
	}
	res, err := c.ExchangeAcks(ctx, connect.NewRequest(&sqlsyncv2.ExchangeAcksRequest{Database: d.name, Acks: acksToPB(acks)}))
	if err != nil {
		return nil, err
	}
	return acksFromPB(res.Msg.GetAcks()), nil
}

func (d dbSync) GetSnapshot(ctx context.Context, p replication.PeerID, part int, cursor []byte) (replication.SnapshotPage, error) {
	c, err := d.m.client(p)
	if err != nil {
		return replication.SnapshotPage{}, err
	}
	res, err := c.GetSnapshot(ctx, connect.NewRequest(&sqlsyncv2.GetSnapshotRequest{Database: d.name, Part: uint32(part), Cursor: cursor}))
	if err != nil {
		return replication.SnapshotPage{}, err
	}
	return pageFromPB(res.Msg), nil
}

func (d dbSync) PushOp(context.Context, replication.PeerID, replication.Op) error { return nil }

// SubscribePush answers a closed stream: with nothing pushed, musql relies on its
// rounds of anti-entropy.
func (d dbSync) SubscribePush(context.Context) (<-chan replication.PeerOp, error) {
	ch := make(chan replication.PeerOp)
	close(ch)
	return ch, nil
}

var errNoDB = connect.NewError(connect.CodeNotFound, errors.New("auth: no such database here"))

// syncHandler answers another auth node's anti-entropy.
type syncHandler struct{ m *musqlSync }

var _ sqlsyncv2connect.SQLSyncServiceHandler = syncHandler{}

func (h syncHandler) storeFor(database string) (*replication.Store, error) {
	s, ok := h.m.store(database)
	if !ok {
		return nil, errNoDB
	}
	return s, nil
}

func (h syncHandler) ExchangeVV(_ context.Context, req *connect.Request[sqlsyncv2.ExchangeVVRequest]) (*connect.Response[sqlsyncv2.ExchangeVVResponse], error) {
	s, err := h.storeFor(req.Msg.GetDatabase())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&sqlsyncv2.ExchangeVVResponse{Vv: vvToPB(s.LocalVV())}), nil
}

func (h syncHandler) GetOps(ctx context.Context, req *connect.Request[sqlsyncv2.GetOpsRequest]) (*connect.Response[sqlsyncv2.GetOpsResponse], error) {
	s, err := h.storeFor(req.Msg.GetDatabase())
	if err != nil {
		return nil, err
	}
	ops, err := s.OpsSince(ctx, req.Msg.GetSite(), req.Msg.GetFromSeq(), int(req.Msg.GetLimit()))
	if errors.Is(err, replication.ErrPruned) {
		return connect.NewResponse(&sqlsyncv2.GetOpsResponse{Pruned: true}), nil
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&sqlsyncv2.GetOpsResponse{Ops: opsToPB(ops)}), nil
}

func (h syncHandler) ExchangeAcks(_ context.Context, req *connect.Request[sqlsyncv2.ExchangeAcksRequest]) (*connect.Response[sqlsyncv2.ExchangeAcksResponse], error) {
	s, err := h.storeFor(req.Msg.GetDatabase())
	if err != nil {
		return nil, err
	}
	s.MergeAcks(acksFromPB(req.Msg.GetAcks()))
	return connect.NewResponse(&sqlsyncv2.ExchangeAcksResponse{Acks: acksToPB(s.Acks())}), nil
}

func (h syncHandler) GetSnapshot(ctx context.Context, req *connect.Request[sqlsyncv2.GetSnapshotRequest]) (*connect.Response[sqlsyncv2.GetSnapshotResponse], error) {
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

func vvToPB(vv replication.VersionVector) []*sqlsyncv2.VVEntry {
	out := make([]*sqlsyncv2.VVEntry, 0, len(vv))
	for site, seq := range vv {
		out = append(out, &sqlsyncv2.VVEntry{Site: site, Seq: seq})
	}
	return out
}

func vvFromPB(in []*sqlsyncv2.VVEntry) replication.VersionVector {
	out := make(replication.VersionVector, len(in))
	for _, e := range in {
		out[e.GetSite()] = e.GetSeq()
	}
	return out
}

func opsToPB(ops []replication.Op) []*sqlsyncv2.Op {
	out := make([]*sqlsyncv2.Op, 0, len(ops))
	for _, op := range ops {
		cells := make([]*sqlsyncv2.Cell, 0, len(op.Cells))
		for _, c := range op.Cells {
			cells = append(cells, &sqlsyncv2.Cell{Col: c.Col, Type: uint32(c.Type), Val: c.Val})
		}
		out = append(out, &sqlsyncv2.Op{Site: op.Site, Seq: op.Seq, Hlc: uint64(op.HLC), Tbl: op.Tbl, Pk: op.PK, Kind: uint32(op.Kind), Cells: cells})
	}
	return out
}

func opsFromPB(ops []*sqlsyncv2.Op) []replication.Op {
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

func acksToPB(acks replication.Acks) []*sqlsyncv2.AckEntry {
	out := make([]*sqlsyncv2.AckEntry, 0, len(acks))
	for site, a := range acks {
		out = append(out, &sqlsyncv2.AckEntry{Site: site, Hlc: uint64(a.HLC), Vv: vvToPB(a.VV)})
	}
	return out
}

func acksFromPB(in []*sqlsyncv2.AckEntry) replication.Acks {
	out := make(replication.Acks, len(in))
	for _, e := range in {
		out[e.GetSite()] = replication.Ack{HLC: replication.HLC(e.GetHlc()), VV: vvFromPB(e.GetVv())}
	}
	return out
}

func pageToPB(p replication.SnapshotPage) *sqlsyncv2.GetSnapshotResponse {
	out := &sqlsyncv2.GetSnapshotResponse{Ops: opsToPB(p.Ops), Floors: vvToPB(p.Floors), Next: p.Next}
	for site, lo := range p.Ranges {
		out.Ranges = append(out.Ranges, &sqlsyncv2.RangeEntry{Site: site, Lo: lo})
	}
	for _, c := range p.Cells {
		out.Cells = append(out.Cells, &sqlsyncv2.ClockCell{Tbl: c.Tbl, Pk: c.PK, Col: c.Col, Hlc: uint64(c.HLC), Site: c.Site, Val: c.Val})
	}
	return out
}

func pageFromPB(p *sqlsyncv2.GetSnapshotResponse) replication.SnapshotPage {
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
