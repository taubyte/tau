package primitives

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/cm/settings"
	"github.com/taubyte/tau/services/manifests"
	placements "github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/worker/engine"
)

// Service is primitives as an instance runs it.
type Service interface {
	service.Service

	// Local is this service as the compute tier's seam, with no stream.
	Local() *Tier

	// WaitForLeader returns once the group knows a leader, maybe this node: from
	// then a write is taken, or refused with who takes it. The group forms off the
	// request path, so a composer that needs one waits here.
	WaitForLeader(ctx context.Context) error
}

// Config is the operator's: how often the lifecycle pass runs, and what a dead
// letter keeps. Zero is each one's default.
type Config struct {
	Sweep      time.Duration    `yaml:"sweep"`
	DeadLetter DeadLetterConfig `yaml:"dead_letter"`
}

// DeadLetterConfig bounds a dead letter by age and size; see DefaultDeadLetterRetention.
type DeadLetterConfig struct {
	Age  time.Duration `yaml:"age"`
	Size int64         `yaml:"size"`
}

// retentionPoll is how often the record store rereads the cloud's retention.
const retentionPoll = time.Minute

// Start runs primitives on an instance: its group opened by the instance, its
// records in a replicated database on the peer, its declarations read through the
// manifests in the instance's region, its clock the instance's, its fires through the
// workloads beside it, and each minute's window handed to the node placement advises.
func (s *server) Descriptor() service.Descriptor { return Descriptor }

func (s *server) Start(ctx context.Context, h service.Host) error {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return err
	}
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return ErrNoConsensus
	}
	views := manifests.ViewsOn(h)
	region := settings.On(h)
	dead := DefaultDeadLetterRetention
	if cfg.DeadLetter.Age != 0 {
		dead.age = cfg.DeadLetter.Age
	}
	if cfg.DeadLetter.Size != 0 {
		dead.size = cfg.DeadLetter.Size
	}
	err := s.assemble(h.Peer().Host(),
		withRegister(views),
		withConsensus(groups),
		withRecords(func(name string) (kvdb.Instance, error) {
			return pkgkvdb.Open(h.Peer(), Descriptor.Name+"/"+name,
				pkgkvdb.WithLogger(logger),
				pkgkvdb.WithRetentionFrom(region.Retention, retentionPoll))
		}),
		withClock(h.Now),
		withSweep(cfg.Sweep),
		withDeadLetterRetention(dead.age, dead.size),
		withWorkloads(workerOn{h}))
	if err != nil {
		views.Close()
		region.Close()
		return err
	}
	advice := placements.NewClient(h)
	self := h.Peer().Host()
	tasking := rpc.ReachRouted(self, string(Protocol), h.Retry(),
		func(ctx context.Context) (libp2ppeer.ID, error) { return clockFor(ctx, h, advice) },
		func() (Clocks, bool) { return s.Local(), true },
		func(p libp2ppeer.ID) (Clocks, error) { return dialClocks(self, p) })
	s.task = func(ctx context.Context, since, upto time.Time) error {
		to, err := tasking.Now(ctx)
		if err != nil {
			return err
		}
		return to.CronTask(ctx, since, upto)
	}
	s.owned = append(s.owned, views, region, tasking, advice)
	s.reportTo(advice)
	if err := s.serve(ctx); err != nil {
		return err
	}
	h.Serve(Protocol, s)
	return nil
}

func dialClocks(h host.Host, id libp2ppeer.ID) (Clocks, error) { return NewClient(h, id) }

// workerOn is the worker its node's discovery names, when it runs one.
type workerOn struct{ h service.Host }

func (w workerOn) Workloads() (Workloads, bool) {
	return service.Local[Workloads](w.h, engine.Protocol)
}
