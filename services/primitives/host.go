package primitives

import (
	"context"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/raft"
	cm "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/primitives/client"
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

func (s *server) Descriptor() service.Descriptor { return Descriptor }

// Start runs primitives on its node: its group opened by the node, its records in a
// replicated database on the peer, its declarations read through the manifests in
// the node's region, its clock the node's, its crons listed and fired by the workers
// discovery finds, and each minute's window handed to the node placement advises.
func (s *server) Start(ctx context.Context) error {
	h, cfg := s.h, s.section
	groups, ok := service.Get[raft.Groups](h)
	if !ok {
		return ErrNoConsensus
	}
	region := cm.New(h.Peer()).Settings()
	s.owned = append(s.owned, region)
	dead := DefaultDeadLetterRetention
	if cfg.DeadLetter.Age != 0 {
		dead.age = cfg.DeadLetter.Age
	}
	if cfg.DeadLetter.Size != 0 {
		dead.size = cfg.DeadLetter.Size
	}
	err := s.assemble(h,
		withConsensus(groups),
		withRecords(func(name string) (kvdb.Instance, error) {
			return pkgkvdb.Open(h.Peer(), Descriptor.Name+"/"+name,
				pkgkvdb.WithLogger(logger),
				pkgkvdb.WithRetentionFrom(cm.Retention{Source: region, Service: Descriptor.Name}, retentionPoll))
		}),
		withClock(h.Now),
		withSweep(cfg.Sweep),
		withDeadLetterRetention(dead.age, dead.size))
	if err != nil {
		return err
	}
	s.reportTo(s.advice)
	if err := s.serve(ctx); err != nil {
		return err
	}
	h.Serve(Protocol, s)
	return nil
}

// clocksOn dials the clocks of a primitives node through c.
type clocksOn struct{ c *client.Client }

func (o clocksOn) Dial(id libp2ppeer.ID) (Clocks, error) {
	remote, err := o.c.At(id)
	if err != nil {
		return nil, err
	}
	return remote, nil
}
