package ingress

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/taubyte/tau/services/plm/uploads"
)

// Service is plm's public half: its routes, attached to its node's HTTP at
// plm.tau.<cloud> (D111), and the questions it may ask the rest of the cloud
// through interfaces. It binds no port and holds no host.Host, so the swarm cannot
// dial it.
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
}

// Option configures an options value; New builds the Service once from the
// validated snapshot.
type Option func(*options) error

type options struct {
	projects  Projects
	callers   Callers
	jobs      Jobs
	vault     Vault
	domains   Domains
	linker    Linker
	assets    Assets
	published Published
	cloudFqdn string

	now  func() time.Time
	logf func(format string, args ...any)
}

// WithProjects is what a caller is authorized against. Required.
func WithProjects(p Projects) Option {
	return func(o *options) error {
		if p == nil {
			return errors.New("build: no projects to authorize against")
		}
		o.projects = p
		return nil
	}
}

// WithJobs is where work is queued. Required, and an interface: ingress never
// builds its own route to jobs.
func WithJobs(b Jobs) Option {
	return func(o *options) error {
		if b == nil {
			return errors.New("build: no queue to push into")
		}
		o.jobs = b
		return nil
	}
}

// WithVault is where secret values are written. Optional: without it the secret
// routes answer as a denial does.
func WithVault(v Vault) Option {
	return func(o *options) error {
		if v == nil {
			return errors.New("build: no vault to write secrets into")
		}
		o.vault = v
		return nil
	}
}

// WithDomains is where a domain claim is signed. Optional: without it the
// claim route answers the 404 a denial gets.
func WithDomains(d Domains) Option {
	return func(o *options) error {
		if d == nil {
			return errors.New("build: no domains to claim with")
		}
		o.domains = d
		return nil
	}
}

// WithLinker reads linked projects from auth's project table, for uploads, which
// it is required by.
func WithLinker(l Linker) Option {
	return func(o *options) error {
		if l == nil {
			return errors.New("build: no linker to record projects with")
		}
		o.linker = l
		return nil
	}
}

// WithAssets is where a finished job's logs and artifacts are read from.
// Optional: without it those routes answer 503.
func WithAssets(a Assets) Option {
	return func(o *options) error {
		if a == nil {
			return errors.New("build: nil assets")
		}
		o.assets = a
		return nil
	}
}

// WithCallers verifies a caller's tau token. Required.
func WithCallers(c Callers) Option {
	return func(o *options) error {
		if c == nil {
			return errors.New("build: no way to verify a caller")
		}
		o.callers = c
		return nil
	}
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

// New validates and allocates and binds nothing until Start. Every required
// dependency is an interface injected through a With… that refuses nil.
func New(cfg Config, opts ...Option) (*Service, error) {
	effective, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}

	o := options{now: time.Now, logf: func(string, ...any) {}}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			// Nothing to unwind: New owns no resource by the time an option
			// runs.
			return nil, fmt.Errorf("build: option: %w", err)
		}
	}

	// Every dependency is checked AFTER the options have run, so a missing one
	// is reported as missing rather than as a nil that surfaces on the first
	// request.
	switch {
	case o.projects == nil:
		return nil, errors.New("build: no projects to authorize against")
	case o.jobs == nil:
		return nil, errors.New("build: no queue to push into")
	case effective.Uploads != "" && o.linker == nil:
		return nil, errors.New("build: uploads need a linker to name the repository an upload is a commit of")
	case o.callers == nil:
		return nil, errors.New("build: no way to verify a caller")
	}

	var held *uploads.Dir
	if effective.Uploads != "" {
		if held, err = uploads.Open(effective.Uploads); err != nil {
			return nil, fmt.Errorf("build: uploads: %w", err)
		}
	}

	s := &Service{
		uploads:   held,
		projects:  o.projects,
		callers:   o.callers,
		jobs:      o.jobs,
		vault:     o.vault,
		domains:   o.domains,
		linker:    o.linker,
		assets:    o.assets,
		published: o.published,
		cfg:       effective,
		cloudFqdn: o.cloudFqdn,
		now:       o.now,
		logf:      o.logf,
	}

	// A bucket lives one refill period.
	s.callerBuckets = newCache[*bucket](s.cfg.CallerCacheMax, max(s.cfg.CallerRate.Per, time.Second), s.now)
	s.globalJobs = newBucket(s.cfg.JobRate, s.now)
	s.router = s.cors(s.mount())

	return s, nil
}

// Handler is the routes, which plm attaches to its node's HTTP.
func (s *Service) Handler() http.Handler { return s.router }

func (s *Service) log(format string, args ...any) { s.logf(format, args...) }

// WithPublished is how a deployment's compiled object is read back for
// `tau build --published`. Optional: without one that route is a 404.
func WithPublished(p Published) Option {
	return func(o *options) error {
		if p == nil {
			return errors.New("build: nil published")
		}
		o.published = p
		return nil
	}
}
