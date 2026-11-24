// Package settings is the region's settings as cm answers them and a service reads
// them. It is cm's, in a package of its own so the services cm itself reads, such as
// manifests, can read them too.
package settings

import (
	"context"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

// The region's settings are the numbers every node computes with alike: two nodes
// holding different replica targets disagree forever about who holds what, so no
// service picks its own. cm answers them. Until a cloud can set them they are
// Defaults; once it can, a change reaches every reader with no restart,
// because a reader keeps an answer only until it is Recheck old. Each
// reader caps what it is given by the nodes discovery finds.

// Recheck is how long a reader keeps the settings before asking cm again.
const Recheck = 30 * time.Second

// Protocol is cm's, which answers the settings beside its certificates.
var Protocol protocol.ID = rpc.Protocol(cmv1connect.CertificateServiceName)

// Region is the region's settings.
type Region struct {
	// Replication is how many nodes hold each database.
	Replication int

	// StorageReplicas is R and StorageBarrier K: how many nodes hold each stored
	// object and index shard, and how many confirm a write.
	StorageReplicas int
	StorageBarrier  int

	// Retention is T: how long a removal is remembered. Zero is the database's own
	// default.
	Retention time.Duration
	// Retentions is a service's own T, by service name, in place of Retention for
	// that service's databases. Zero or absent is Retention.
	Retentions map[string]time.Duration

	// PlacementCandidates is how many nodes placement names for one resource.
	PlacementCandidates int
	// PlacementStale is how old a service's last report to placement may be before
	// placement's garbage collector checks on it, and PlacementGone how long
	// placement keeps what a node reported once it cannot reach the node.
	PlacementStale time.Duration
	PlacementGone  time.Duration
	// PlacementLoad is how much one node of a service may be handling before another
	// takes the same resource as well: a proxy's connections.
	PlacementLoad int

	// Revisions is how many of a deployment's revisions manifests keeps, the
	// current one among them; older ones are pruned.
	Revisions int
}

// Defaults is what cm answers while nothing has set the region's. Two copies
// of a database, since one dies with its node; three of an object, the figure the
// storage shard arithmetic is sized for, with two confirming a write, since waiting
// for all three makes one slow node the region's write latency. Placement names
// three nodes per resource, checks on a service three of its 10-second report
// intervals late, forgets a node two minutes after it cannot reach it, and has a
// second node take a resource as well once one is handling a thousand things.
// Manifests keeps a deployment's last three revisions.
func Defaults() Region {
	return Region{
		Replication: 2, StorageReplicas: 3, StorageBarrier: 2,
		PlacementCandidates: 3, PlacementStale: 30 * time.Second, PlacementGone: 2 * time.Minute,
		PlacementLoad: 1000, Revisions: DefaultRevisions,
	}
}

// DefaultRevisions is how many revisions of a deployment a region keeps unless its
// cm is configured otherwise.
const DefaultRevisions = 3

// Source answers the region's settings: cm, or a test's stand-in for it.
type Source interface {
	Settings(ctx context.Context) (Region, error)
}

// Serve mounts the settings service over src.
func Serve(mux *http.ServeMux, src Source) {
	mux.Handle(cmv1connect.NewSettingsServiceHandler(settingsHandler{src}, codec.Option()))
}

type settingsHandler struct{ src Source }

var _ cmv1connect.SettingsServiceHandler = settingsHandler{}

func (h settingsHandler) Current(ctx context.Context, _ *connect.Request[cmv1.Empty]) (*connect.Response[cmv1.Settings], error) {
	s, err := h.src.Settings(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(&cmv1.Settings{
		Replication:        uint32(s.Replication),
		StorageReplicas:    uint32(s.StorageReplicas),
		StorageBarrier:     uint32(s.StorageBarrier),
		RetentionMs:        s.Retention.Milliseconds(),
		ServiceRetentionMs: millis(s.Retentions),

		PlacementCandidates: uint32(s.PlacementCandidates),
		PlacementStaleMs:    s.PlacementStale.Milliseconds(),
		PlacementGoneMs:     s.PlacementGone.Milliseconds(),
		PlacementLoad:       uint32(s.PlacementLoad),
		Revisions:           uint32(s.Revisions),
	}), nil
}

// settingsAt is cm on another node.
type settingsAt struct {
	conn *rpc.Client
	svc  cmv1connect.SettingsServiceClient
}

func dial(h host.Host, id libp2ppeer.ID) (Source, error) {
	conn, err := rpc.NewClient(h, id, Protocol)
	if err != nil {
		return nil, err
	}
	return settingsAt{conn: conn, svc: cmv1connect.NewSettingsServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

func (a settingsAt) Settings(ctx context.Context) (Region, error) {
	res, err := a.svc.Current(ctx, connect.NewRequest(&cmv1.Empty{}))
	if err != nil {
		return Region{}, err
	}
	return Region{
		Replication:     int(res.Msg.GetReplication()),
		StorageReplicas: int(res.Msg.GetStorageReplicas()),
		StorageBarrier:  int(res.Msg.GetStorageBarrier()),
		Retention:       time.Duration(res.Msg.GetRetentionMs()) * time.Millisecond,
		Retentions:      durations(res.Msg.GetServiceRetentionMs()),

		PlacementCandidates: int(res.Msg.GetPlacementCandidates()),
		PlacementStale:      time.Duration(res.Msg.GetPlacementStaleMs()) * time.Millisecond,
		PlacementGone:       time.Duration(res.Msg.GetPlacementGoneMs()) * time.Millisecond,
		PlacementLoad:       int(res.Msg.GetPlacementLoad()),
		Revisions:           int(res.Msg.GetRevisions()),
	}, nil
}

func millis(by map[string]time.Duration) map[string]int64 {
	if len(by) == 0 {
		return nil
	}
	out := make(map[string]int64, len(by))
	for k, d := range by {
		out[k] = d.Milliseconds()
	}
	return out
}

func durations(by map[string]int64) map[string]time.Duration {
	if len(by) == 0 {
		return nil
	}
	out := make(map[string]time.Duration, len(by))
	for k, ms := range by {
		out[k] = time.Duration(ms) * time.Millisecond
	}
	return out
}

func (a settingsAt) Close() error {
	a.conn.Close()
	return nil
}

// Client is the region's settings as a service reads them: from the cm on
// its node when there is one, else from one discovery names, kept for
// Recheck. A failed ask keeps the last answer; with none it is an error, so
// a reader that never heard from cm cannot compute with numbers it guessed.
type Client struct {
	reach *rpc.Reacher[Source]
	now   func() time.Time

	mu      sync.Mutex
	held    Region
	heard   bool
	askedAt time.Time
}

// On is the region's settings as services on h read them.
func On(h service.Host) *Client {
	return &Client{reach: service.Reach(h, Protocol, dial), now: time.Now}
}

// Settings is the region's settings, kept for Recheck.
func (c *Client) Settings(ctx context.Context) (Region, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.heard && c.now().Sub(c.askedAt) < Recheck {
		return c.held, nil
	}
	// AN ANSWER HELD IS KEPT RATHER THAN WAITED PAST: once cm has answered, asking
	// again is one attempt, and the wait for cm is only before its first answer.
	if c.heard {
		if src, err := c.reach.Try(ctx); err == nil {
			if s, err := src.Settings(ctx); err == nil {
				c.held, c.askedAt = s, c.now()
			}
		}
		return c.held, nil
	}
	var s Region
	err := c.reach.Do(ctx, func(src Source) error {
		var err error
		s, err = src.Settings(ctx)
		return err
	})
	if err == nil {
		c.held, c.heard, c.askedAt = s, true, c.now()
		return s, nil
	}
	return Region{}, err
}

// Wait returns once cm has answered, asking again every second: a service does not
// start until it has what it needs.
func (c *Client) Wait(ctx context.Context) (Region, error) {
	for {
		s, err := c.Settings(ctx)
		if err == nil {
			return s, nil
		}
		select {
		case <-ctx.Done():
			return Region{}, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// Of is one service's T: its own when the region's settings name one, else the
// region's.
func (r Region) Of(service string) time.Duration {
	if t := r.Retentions[service]; t != 0 {
		return t
	}
	return r.Retention
}

// Retention is the T the databases of Service keep, as Source says.
type Retention struct {
	Source  Source
	Service string
}

var _ kvdb.Retention = Retention{}

func (r Retention) Retention(ctx context.Context) (time.Duration, error) {
	s, err := r.Source.Settings(ctx)
	if err != nil {
		return 0, err
	}
	return s.Of(r.Service), nil
}

// Close releases the stream to cm on another node.
func (c *Client) Close() error { return c.reach.Close() }
