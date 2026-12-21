package ingress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	auth "github.com/taubyte/tau/services/auth/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
	"github.com/taubyte/tau/services/plm/linked"
)

// Defaults, each a Config field set through New, never a shared package global.
const (
	// DefaultCallTimeout bounds one call into jobs or auth, so a silent
	// one costs bounded memory on internet-facing connections.
	DefaultCallTimeout = 30 * time.Second
	// DefaultCallerCacheMax bounds the per-credential rate limiter, keyed by a
	// digest of a string a stranger chooses; see ratelimit.go for what that
	// ceiling costs.
	DefaultCallerCacheMax = 1024
	// DefaultFollowBackoff and DefaultFollowBackoffMax pace a follow asking
	// again for a log no node is writing yet: the first wait, doubled per ask
	// up to the ceiling. Each ask walks the plm nodes, the leader's answer
	// behind a barrier, so the ceiling is what a long queue costs per viewer.
	DefaultFollowBackoff    = 500 * time.Millisecond
	DefaultFollowBackoffMax = 2 * time.Second
)

// The two limits on the job API (ratelimit.go). Defaults, so an unconfigured
// Config is limited.
var (
	// DefaultCallerRate is one credential's share of the job API: about one request a
	// second, with a minute of burst.
	DefaultCallerRate = Rate{Burst: 60, Per: time.Minute}
	// DefaultJobRate is the job API's ceiling on one node, the bound that holds since
	// a new bearer token gets a fresh per-credential bucket.
	DefaultJobRate = Rate{Burst: 600, Per: time.Minute}
)

// Rate is a token bucket: Burst requests may arrive at once, and the bucket
// refills at Burst tokens per Per.
type Rate struct {
	Burst int           `yaml:"burst"`
	Per   time.Duration `yaml:"per"`
}

func (r Rate) valid() error {
	if r.Burst < 0 {
		return fmt.Errorf("build: rate burst must not be negative, got %d", r.Burst)
	}
	if r.Per < 0 {
		return fmt.Errorf("build: rate period must not be negative, got %s", r.Per)
	}
	if r.Burst > 0 && r.Per == 0 {
		return fmt.Errorf("build: a rate of %d has no period", r.Burst)
	}
	return nil
}

// Config is what an operator declared. A plain value: no live objects, no
// setters, and it round-trips through yaml.
type Config struct {
	// CallTimeout bounds one call out of this process. Zero means
	// DefaultCallTimeout.
	CallTimeout time.Duration `yaml:"callTimeout"`

	// EligibleRefs are the refs a build is asked for; nil means
	// plmclient.DefaultEligibleRefs. The same key the queue reads, so a build
	// asked for a ref it would refuse is refused before anything is kept.
	EligibleRefs []string `yaml:"eligibleRefs,omitempty"`

	// Origins are the browser origins (scheme://host[:port]) whose pages may call this
	// ingress; no cookie is ever accepted (cors.go).
	Origins []string `yaml:"origins,omitempty"`

	// CallerRate limits one credential, JobRate the job routes. A zero Rate means
	// the default; turning one off takes a period with a burst of zero.
	CallerRate Rate `yaml:"callerRate"`
	JobRate    Rate `yaml:"jobRate"`

	// CallerCacheMax bounds how many credentials' buckets this process keeps.
	// Zero means DefaultCallerCacheMax.
	CallerCacheMax int `yaml:"callerCacheMax"`

	// FollowBackoff and FollowBackoffMax pace a follow of a job whose log no
	// node is writing yet (jobapi.go). Zero means the matching default.
	FollowBackoff    time.Duration `yaml:"followBackoff"`
	FollowBackoffMax time.Duration `yaml:"followBackoffMax"`

	// Uploads is the directory a development cloud keeps a developer's build in
	// (pkg/uploads); empty is a cloud with no upload door, which is every
	// cloud but a development one. A builder names the same directory to read them.
	Uploads string `yaml:"uploads"`
}

// Valid is why routes could not run with c, or nil.
func (c Config) Valid() error {
	_, err := c.withDefaults()
	return err
}

func (c Config) withDefaults() (Config, error) {
	type namedDuration struct {
		name  string
		value time.Duration
	}
	for _, d := range []namedDuration{
		{"callTimeout", c.CallTimeout},
		{"followBackoff", c.FollowBackoff},
		{"followBackoffMax", c.FollowBackoffMax},
	} {
		if d.value < 0 {
			return c, fmt.Errorf("build: %s must not be negative", d.name)
		}
	}
	if c.CallerCacheMax < 0 {
		return c, fmt.Errorf("build: callerCacheMax must not be negative")
	}
	if err := c.CallerRate.valid(); err != nil {
		return c, fmt.Errorf("build: callerRate: %w", err)
	}
	if err := c.JobRate.valid(); err != nil {
		return c, fmt.Errorf("build: jobRate: %w", err)
	}
	for _, ref := range c.EligibleRefs {
		if ref == "" {
			return c, fmt.Errorf("build: eligibleRefs holds an empty ref")
		}
	}

	if c.CallTimeout == 0 {
		c.CallTimeout = DefaultCallTimeout
	}
	if c.EligibleRefs == nil {
		c.EligibleRefs = plmclient.DefaultEligibleRefs()
	}
	if c.CallerCacheMax == 0 {
		c.CallerCacheMax = DefaultCallerCacheMax
	}
	if c.FollowBackoff == 0 {
		c.FollowBackoff = DefaultFollowBackoff
	}
	if c.FollowBackoffMax == 0 {
		c.FollowBackoffMax = DefaultFollowBackoffMax
	}
	if c.FollowBackoffMax < c.FollowBackoff {
		c.FollowBackoffMax = c.FollowBackoff
	}
	if c.CallerRate == (Rate{}) {
		c.CallerRate = DefaultCallerRate
	}
	if c.JobRate == (Rate{}) {
		c.JobRate = DefaultJobRate
	}
	return c, nil
}

// Push is a build somebody asked for: plm.proto's PushEvent, nothing else. It is
// queued for its project alone.
type Push struct {
	Project    string
	Repository string
	Ref        string
	Commit     string
}

// Projects is auth's links, as authorization reads them.
type Projects interface {
	// Role is user's role on a project; one they hold none on is NotFound.
	Role(ctx context.Context, projectID, user string) (auth.Role, error)
	// Projects is every project a repository belongs to; one no project owns
	// is NotFound.
	Projects(ctx context.Context, repositoryKey string) ([]string, error)
}

// Callers resolves a tau token into the user auth issued it to. A token auth
// refuses is ErrBadCredential or an Unauthenticated connect error.
type Callers interface {
	Caller(ctx context.Context, token string) (string, error)
}

// Vault is the vault as this role sees it: set and list, never get, so a
// stolen token can overwrite secrets but never read them. Optional; without it
// every route answers the same 404 a denial gets.
type Vault interface {
	Set(ctx context.Context, project, environment, name string, value []byte) error
	Delete(ctx context.Context, project, environment, name string) error
	List(ctx context.Context, project, environment string) ([]string, error)
}

// Linker is auth's links as an upload reads them: the repositories a project is
// linked to.
type Linker interface {
	// ProjectRecord is one linked project; an unknown id is linked.ErrNotLinked.
	ProjectRecord(ctx context.Context, projectID string) (linked.Record, error)
}

// Jobs is build's private side as ingress sees it: plm.proto's five RPCs
// and nothing else, an interface so routes test against a fake.
type Jobs interface {
	// Enqueue queues a push, answering the job of each project it was queued for.
	Enqueue(ctx context.Context, push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error)
	Get(ctx context.Context, jobID string) (*plmv1.Job, error)
	// List hands each id to emit as it arrives, so neither ingress nor jobs
	// has to hold a project's whole job history to answer.
	List(ctx context.Context, projectID string, emit func(jobID string) error) error
	Cancel(ctx context.Context, jobID string) error
	Retry(ctx context.Context, jobID string) error
	// Follow streams one run's output from `from` and returns the offset reached; only
	// the writer answers. Unavailable from all is a log not yet written;
	// FailedPrecondition is an ended run.
	Follow(ctx context.Context, jobID string, attempt int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error)
	// Snapshot is Follow up to what the log holds when it is asked: it ends
	// there while the build goes on.
	Snapshot(ctx context.Context, jobID string, attempt int32, from int64, emit func(*plmv1.Job_Event) error) (int64, error)
}

// ErrBadCredential is a token auth refused outright.
var ErrBadCredential = errors.New("build: the credential is not accepted")

// Assets reads what a build stored, by the content id a job records.
type Assets interface {
	Read(ctx context.Context, cid string) (io.ReadCloser, error)
}
