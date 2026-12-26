package gc

import (
	"context"
	"fmt"
	"time"

	"github.com/ipfs/go-log/v2"
)

var logger = log.Logger("tau.containers.gc")

type config struct {
	interval  time.Duration
	maxAge    time.Duration
	reference string
	spared    Spared
}

const (
	DefaultInterval = 30 * time.Minute
	DefaultMaxAge   = 24 * time.Hour
)

// Backend is what a collector sweeps: a container backend, or a client over one.
type Backend interface {
	Clean(ctx context.Context, age time.Duration, reference string, spare ...string) error
}

// Spared names the images a sweep leaves whatever their age: the ones something
// still runs. An error skips the sweep, since one made from part of the answer
// would remove an image that is still run.
type Spared interface {
	Spared(ctx context.Context) ([]string, error)
}

// Collector removes a backend's images once they are older than its age, sparing
// what it is told to.
type Collector struct {
	backend Backend
	config
}

// New is a collector over backend.
func New(backend Backend, options ...Option) (*Collector, error) {
	c := &Collector{backend: backend, config: config{interval: DefaultInterval, maxAge: DefaultMaxAge}}
	for _, opt := range options {
		if err := opt(&c.config); err != nil {
			return nil, err
		}
	}
	if c.interval <= 0 {
		return nil, fmt.Errorf("gc: an interval of %s sweeps without end", c.interval)
	}
	return c, nil
}

// Sweep removes, once, the images in the collector's scope older than its age that
// are not spared.
func (c *Collector) Sweep(ctx context.Context) error {
	var spare []string
	if c.spared != nil {
		var err error
		if spare, err = c.spared.Spared(ctx); err != nil {
			return fmt.Errorf("gc: not sweeping, as what is still run is not known: %w", err)
		}
	}
	return c.backend.Clean(ctx, c.maxAge, c.reference, spare...)
}

// Run sweeps every interval until ctx ends.
func (c *Collector) Run(ctx context.Context) {
	tick := time.NewTicker(c.interval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			// A sweep that cannot reclaim anything is how a node runs out of
			// disk, so say so rather than dropping the error.
			if err := c.Sweep(ctx); err != nil {
				logger.Errorf("image cleanup failed: %s", err)
			}
		case <-ctx.Done():
			return
		}
	}
}
