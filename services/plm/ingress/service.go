package ingress

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/plm/uploads"
)

// Service is plm's public half: its routes, attached to its node's HTTP at
// plm.tau.<cloud> (D111), and the clients it asks the rest of the cloud through. It
// binds no port and holds no host.Host, so the swarm cannot dial it.
type Service struct {
	projects  Projects
	callers   Callers
	jobs      Jobs
	vault     Vault
	domains   Domains
	linker    Linker
	assets    Assets
	uploads   *uploads.Dir
	published Published
	cfg       Config
	cloudFqdn string

	now    func() time.Time
	logf   func(string, ...any)
	router http.Handler

	// The job API's two limiters (ratelimit.go).
	callerBuckets *cache[*bucket]
	globalJobs    *bucket

	// also is the clients the Service opened, closed with it.
	also []io.Closer
}

// Option configures an options value; New builds the Service once from the
// validated snapshot.
type Option func(*options) error

type options struct {
	cloudFqdn string

	now  func() time.Time
	logf func(format string, args ...any)
}

// WithCloudFqdn is the cloud's zone, which GET /cloud answers with.
func WithCloudFqdn(fqdn string) Option {
	return func(o *options) error {
		o.cloudFqdn = strings.ToLower(strings.Trim(fqdn, "."))
		return nil
	}
}

// WithClock replaces the time source for the rate limiters.
func WithClock(now func() time.Time) Option {
	return func(o *options) error {
		if now == nil {
			return errors.New("build: clock must not be nil")
		}
		o.now = now
		return nil
	}
}

// WithLogger replaces where this service says what it refused and why; most
// refusals answer a stranger with only a status, so the log is the only place the
// reason exists.
func WithLogger(logf func(format string, args ...any)) Option {
	return func(o *options) error {
		if logf == nil {
			return errors.New("build: logger must not be nil")
		}
		o.logf = logf
		return nil
	}
}

// New is plm's routes on h, asking jobs for plm's own jobs and the rest of the cloud
// through clients it builds from h, each found by discovery. It binds nothing.
func New(h service.Host, cfg Config, jobs Jobs, opts ...Option) (*Service, error) {
	effective, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	if jobs == nil {
		return nil, errors.New("build: no queue to push into")
	}

	o := options{now: time.Now, logf: func(string, ...any) {}}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			// Nothing to unwind: New owns no resource by the time an option
			// runs.
			return nil, fmt.Errorf("build: option: %w", err)
		}
	}

	var held *uploads.Dir
	if effective.Uploads != "" {
		if held, err = uploads.Open(effective.Uploads); err != nil {
			return nil, fmt.Errorf("build: uploads: %w", err)
		}
	}

	r, also, err := reach(h)
	if err != nil {
		return nil, errors.Join(err, closeAll(also))
	}
	s := &Service{
		uploads:   held,
		projects:  r.projects,
		callers:   r.callers,
		jobs:      jobs,
		vault:     r.vault,
		domains:   r.domains,
		linker:    r.linker,
		assets:    r.assets,
		published: r.published,
		cfg:       effective,
		cloudFqdn: o.cloudFqdn,
		now:       o.now,
		logf:      o.logf,
		also:      also,
	}

	// A bucket lives one refill period.
	s.callerBuckets = newCache[*bucket](s.cfg.CallerCacheMax, max(s.cfg.CallerRate.Per, time.Second), s.now)
	s.globalJobs = newBucket(s.cfg.JobRate, s.now)
	s.router = s.cors(s.mount())

	return s, nil
}

// Handler is the routes, which plm attaches to its node's HTTP.
func (s *Service) Handler() http.Handler { return s.router }

// Close closes the clients the routes ask the cloud through.
func (s *Service) Close() error { return closeAll(s.also) }

func closeAll(cs []io.Closer) error {
	var errs []error
	for i := len(cs) - 1; i >= 0; i-- {
		errs = append(errs, cs[i].Close())
	}
	return errors.Join(errs...)
}

func (s *Service) log(format string, args ...any) { s.logf(format, args...) }
