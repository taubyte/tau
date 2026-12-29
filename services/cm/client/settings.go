// Package client is how other services reach cm: the region's settings and the
// cloud's certificates.
package client

import (
	"context"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/kvdb"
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

	// RegistryReplicas is how many registry nodes hold each artifact's bytes, and
	// RegistryBarrier how many hold them before a keep returns.
	RegistryReplicas int
	RegistryBarrier  int

	// ArtifactVersions is how many builds of each resource an environment keeps,
	// and ArtifactSize the most, in bytes, its artifacts may take, where its
	// project does not say. Zero is no limit.
	ArtifactVersions int
	ArtifactSize     int64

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
// for all three makes one slow node the region's write latency; an artifact the same.
// Placement names three nodes per resource, checks on a service three of its 10-second report
// intervals late, forgets a node two minutes after it cannot reach it, and has a
// second node take a resource as well once one is handling a thousand things.
// Manifests keeps a deployment's last three revisions. An environment keeps ten
// builds of each resource, within 20 GiB.
func Defaults() Region {
	return Region{
		Replication: 2, StorageReplicas: 3, StorageBarrier: 2, RegistryReplicas: 3, RegistryBarrier: 2,
		ArtifactVersions: 10, ArtifactSize: 20 << 30,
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

// Wire is the settings as cm answers them.
func (r Region) Wire() *cmv1.Settings {
	return &cmv1.Settings{
		Replication:        uint32(r.Replication),
		StorageReplicas:    uint32(r.StorageReplicas),
		StorageBarrier:     uint32(r.StorageBarrier),
		RegistryReplicas:   uint32(r.RegistryReplicas),
		RegistryBarrier:    uint32(r.RegistryBarrier),
		ArtifactVersions:   uint32(r.ArtifactVersions),
		ArtifactSize:       r.ArtifactSize,
		RetentionMs:        r.Retention.Milliseconds(),
		ServiceRetentionMs: millis(r.Retentions),

		PlacementCandidates: uint32(r.PlacementCandidates),
		PlacementStaleMs:    r.PlacementStale.Milliseconds(),
		PlacementGoneMs:     r.PlacementGone.Milliseconds(),
		PlacementLoad:       uint32(r.PlacementLoad),
		Revisions:           uint32(r.Revisions),
	}
}

// settingsAt is cm on another node.
type settingsAt struct {
	conn *rpc.Client
	svc  cmv1connect.SettingsServiceClient
}

// sources dials cm's settings.
type sources struct{}

func (sources) Dial(h host.Host, id libp2ppeer.ID) (Source, error) {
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

		RegistryReplicas: int(res.Msg.GetRegistryReplicas()),
		RegistryBarrier:  int(res.Msg.GetRegistryBarrier()),
		ArtifactVersions: int(res.Msg.GetArtifactVersions()),
		ArtifactSize:     res.Msg.GetArtifactSize(),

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

// Settings is the region's settings as a service reads them: from the cm on
// its node when there is one, else from one discovery names, kept for
// Recheck. A failed ask keeps the last answer; with none it is an error, so
// a reader that never heard from cm cannot compute with numbers it guessed.
type Settings struct {
	reach *rpc.Reacher[Source]
	now   func() time.Time

	mu      sync.Mutex
	held    Region
	heard   bool
	askedAt time.Time
}

// Settings is the region's settings, kept for Recheck.
func (c *Settings) Settings(ctx context.Context) (Region, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// AN ANSWER HELD IS KEPT RATHER THAN WAITED PAST: once cm has answered, asking
	// again is one attempt, and the wait for cm is only before its first answer.
	if c.heard {
		return c.known(ctx)
	}
	var s Region
	err := c.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, src Source) error {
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

// Known is the region's settings as far as they are known now: those Settings
// keeps, asking cm once when they are stale or there are none, and never waiting
// for it. It is for work a later call redoes, which a wait would only delay.
func (c *Settings) Known(ctx context.Context) (Region, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.known(ctx)
}

func (c *Settings) known(ctx context.Context) (Region, error) {
	if c.heard && c.now().Sub(c.askedAt) < Recheck {
		return c.held, nil
	}
	err := c.askOnce(ctx)
	if err != nil && !c.heard {
		return Region{}, err
	}
	return c.held, nil
}

// askOnce asks cm once, keeping its answer.
func (c *Settings) askOnce(ctx context.Context) error {
	src, err := c.reach.Try(ctx)
	if err != nil {
		return err
	}
	s, err := src.Settings(ctx)
	if err != nil {
		return err
	}
	c.held, c.heard, c.askedAt = s, true, c.now()
	return nil
}

// Wait returns once cm has answered, asking again every second: a service does not
// start until it has what it needs.
func (c *Settings) Wait(ctx context.Context) (Region, error) {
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
func (c *Settings) Close() error { return c.reach.Close() }
