package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/taubyte/tau/pkg/clients/git/drivers"
	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/rendezvous"
)

// Defaults, each a Config field, never a shared package global.
const (
	// DefaultMaxBodyBytes bounds a webhook body; GitHub's push payloads stay well
	// under a mebibyte, and a stranger must not decide how much this process reads.
	DefaultMaxBodyBytes = 1 << 20
	// DefaultCallTimeout bounds one call into auth or plm, and one read of a
	// repository, so a silent one costs bounded memory on internet-facing
	// connections.
	DefaultCallTimeout = 30 * time.Second
	// DefaultSecretCacheTTL is how long a hook's registration is believed, bounding
	// how long a replaced secret or an unlinked project's deliveries still verify.
	DefaultSecretCacheTTL = time.Minute
	// DefaultSecretCacheMax bounds the cache and the per-hook rate limiter alike,
	// both keyed by a string a stranger chooses.
	DefaultSecretCacheMax = 1024
	// DefaultHookSecretGrace is how long a replaced hook secret still verifies, for
	// in-flight deliveries and forges not yet updated; auth keeps the secret a link's
	// new one replaced, with when.
	DefaultHookSecretGrace = time.Hour

	// DefaultStreamBackoff and DefaultStreamBackoffMax bound how soon a forge event
	// stream that broke is opened again: the first wait, doubled per failure up to
	// the ceiling, and back to the first once one connects.
	DefaultStreamBackoff    = time.Second
	DefaultStreamBackoffMax = time.Minute
	// DefaultStreamResync is how often a connected stream's proven repositories have
	// their heads compared anyway, since a stream has no replay (streams.go).
	DefaultStreamResync = 5 * time.Minute

	// DefaultHeadsEvery and DefaultHeadsEveryMax pace the reads of each proven link's
	// heads (heads.go): the first, again after a read that found a head moved, and
	// the ceiling a quiet repository's wait doubles up to.
	DefaultHeadsEvery    = time.Minute
	DefaultHeadsEveryMax = 15 * time.Minute
	// DefaultHeadsReaders is how many links' heads one node reads at once.
	DefaultHeadsReaders = 8
)

// The two webhook limits (ratelimit.go). They also bound hook lookups: an admitted
// request makes at most one.
var (
	DefaultHookRate    = Rate{Burst: 30, Per: time.Minute}
	DefaultWebhookRate = Rate{Burst: 300, Per: time.Minute}
)

// Rate is a token bucket: Burst requests may arrive at once, and the bucket
// refills at Burst tokens per Per.
type Rate struct {
	Burst int           `yaml:"burst"`
	Per   time.Duration `yaml:"per"`
}

func (r Rate) valid() error {
	if r.Burst < 0 {
		return fmt.Errorf("forge: rate burst must not be negative, got %d", r.Burst)
	}
	if r.Per < 0 {
		return fmt.Errorf("forge: rate period must not be negative, got %s", r.Per)
	}
	if r.Burst > 0 && r.Per == 0 {
		return fmt.Errorf("forge: a rate of %d has no period", r.Burst)
	}
	return nil
}

// Config is forge's section, and the cloud-wide forges it reads. A plain value
// that round-trips through yaml.
type Config struct {
	// MaxBodyBytes bounds one webhook body. Zero means DefaultMaxBodyBytes.
	MaxBodyBytes int64 `yaml:"maxBodyBytes"`

	// CallTimeout bounds one call out of this process. Zero means
	// DefaultCallTimeout.
	CallTimeout time.Duration `yaml:"callTimeout"`

	// HookRate limits one hook id, WebhookRate the webhook route. A zero Rate means
	// the default; turning one off takes a period with a burst of zero.
	HookRate    Rate `yaml:"hookRate"`
	WebhookRate Rate `yaml:"webhookRate"`

	// SecretCacheTTL and SecretCacheMax bound how long and how much of auth's
	// answer this process keeps. Zero means the matching default.
	SecretCacheTTL time.Duration `yaml:"secretCacheTTL"`
	SecretCacheMax int           `yaml:"secretCacheMax"`

	// HookSecretGrace is how long a rotated hook secret's previous value is still
	// accepted. Zero means the default.
	HookSecretGrace time.Duration `yaml:"hookSecretGrace"`

	// StreamBackoff, StreamBackoffMax and StreamResync pace the forge event streams
	// (streams.go). Zero means the matching default.
	StreamBackoff    time.Duration `yaml:"streamBackoff"`
	StreamBackoffMax time.Duration `yaml:"streamBackoffMax"`
	StreamResync     time.Duration `yaml:"streamResync"`

	// HeadsEvery, HeadsEveryMax and HeadsReaders pace the reads of each proven link's
	// heads with its deploy key (heads.go). Zero means the matching default.
	HeadsEvery    time.Duration `yaml:"headsEvery"`
	HeadsEveryMax time.Duration `yaml:"headsEveryMax"`
	HeadsReaders  int           `yaml:"headsReaders"`

	// Forges is the cloud's git hosts, a cloud-wide key.
	Forges []drivers.Forge `yaml:"forges,omitempty"`
}

func (c Config) withDefaults() (Config, error) {
	type namedDuration struct {
		name  string
		value time.Duration
	}
	for _, d := range []namedDuration{
		{"callTimeout", c.CallTimeout},
		{"secretCacheTTL", c.SecretCacheTTL},
		{"hookSecretGrace", c.HookSecretGrace},
		{"streamBackoff", c.StreamBackoff},
		{"streamBackoffMax", c.StreamBackoffMax},
		{"streamResync", c.StreamResync},
		{"headsEvery", c.HeadsEvery},
		{"headsEveryMax", c.HeadsEveryMax},
	} {
		if d.value < 0 {
			return c, fmt.Errorf("forge: %s must not be negative", d.name)
		}
	}
	if c.MaxBodyBytes < 0 {
		return c, errors.New("forge: maxBodyBytes must not be negative")
	}
	if c.SecretCacheMax < 0 {
		return c, errors.New("forge: secretCacheMax must not be negative")
	}
	if c.HeadsReaders < 0 {
		return c, errors.New("forge: headsReaders must not be negative")
	}
	if err := c.HookRate.valid(); err != nil {
		return c, fmt.Errorf("forge: hookRate: %w", err)
	}
	if err := c.WebhookRate.valid(); err != nil {
		return c, fmt.Errorf("forge: webhookRate: %w", err)
	}

	if c.MaxBodyBytes == 0 {
		c.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if c.CallTimeout == 0 {
		c.CallTimeout = DefaultCallTimeout
	}
	if c.SecretCacheTTL == 0 {
		c.SecretCacheTTL = DefaultSecretCacheTTL
	}
	if c.SecretCacheMax == 0 {
		c.SecretCacheMax = DefaultSecretCacheMax
	}
	if c.HookSecretGrace == 0 {
		c.HookSecretGrace = DefaultHookSecretGrace
	}
	if c.StreamBackoff == 0 {
		c.StreamBackoff = DefaultStreamBackoff
	}
	if c.StreamBackoffMax == 0 {
		c.StreamBackoffMax = DefaultStreamBackoffMax
	}
	if c.StreamBackoffMax < c.StreamBackoff {
		c.StreamBackoffMax = c.StreamBackoff
	}
	if c.StreamResync == 0 {
		c.StreamResync = DefaultStreamResync
	}
	if c.HeadsEvery == 0 {
		c.HeadsEvery = DefaultHeadsEvery
	}
	if c.HeadsEveryMax == 0 {
		c.HeadsEveryMax = DefaultHeadsEveryMax
	}
	if c.HeadsEveryMax < c.HeadsEvery {
		c.HeadsEveryMax = c.HeadsEvery
	}
	if c.HeadsReaders == 0 {
		c.HeadsReaders = DefaultHeadsReaders
	}
	if c.HookRate == (Rate{}) {
		c.HookRate = DefaultHookRate
	}
	if c.WebhookRate == (Rate{}) {
		c.WebhookRate = DefaultWebhookRate
	}
	return c, nil
}

// Hook verifies a delivery addressed to one project: each repository with its own
// webhook secret, so a signature is good for its own repository only.
type Hook struct {
	Project      string
	Repositories []HookRepository
}

// HookRepository is one linked repository, whether forge has proven its link, and
// its webhook secret, with the secret that one replaced and when, if auth still
// keeps it. Relink is the secret of the credentials a relink handed auth, which
// RelinkCredentials names, while forge has yet to prove them.
type HookRepository struct {
	Key    string
	Proven bool
	Secret []byte

	Previous []byte
	Replaced time.Time

	Relink            []byte
	RelinkCredentials string
}

// ErrNoHook is a project this cloud cannot verify a delivery for; an answer the
// route denies, unlike a failure to ask (503).
var ErrNoHook = errors.New("forge: no hook for this project")

// Hooks is a project's webhook, from the links auth keeps and their credentials.
type Hooks interface {
	// Hook returns project's hook, or ErrNoHook.
	Hook(ctx context.Context, project string) (Hook, error)
}

// Links is auth's links as forge reads and proves them (auth.LinksOn): a project's
// or a repository's, every one when neither is named, pending ones too; a link's
// hook secret and its deploy key, each asked for alone, and a relink's; the writes
// that prove a link and a relink; and the one saying whether its deploy key still
// reads the repository.
type Links interface {
	Linked(ctx context.Context, project, repository string) ([]*authv1.RepositoryLink, error)
	HookSecret(ctx context.Context, project, repository string) (*authv1.LinkHookSecret, error)
	DeployKey(ctx context.Context, project, repository string) (string, error)
	RelinkHookSecret(ctx context.Context, project, repository, credentials string) (*authv1.LinkHookSecret, error)
	RelinkDeployKey(ctx context.Context, project, repository, credentials string) (string, error)
	Prove(ctx context.Context, project, repository string) error
	ProveRelink(ctx context.Context, project, repository, credentials string) error
	KeyRead(ctx context.Context, project, repository string, refused bool) error
}

// Deliveries authenticates a webhook delivery and says what it means; an interface
// since the git host is the repository's answer.
type Deliveries interface {
	// Verify checks one delivery against its hook under the repository's own scheme
	// and secret and returns the push; a delivery naming another repository does not
	// verify. A delivery that verified names its repository whatever it was:
	// ErrNotAPush and ErrRefDeleted are genuine non-builds, ErrMalformed a genuine
	// delivery with no usable push. ErrUnverified is not genuine; anything else is a
	// hook that cannot be checked.
	Verify(hook Hook, header http.Header, body []byte) (Push, error)
}

// Push is what a verified delivery means: plm.proto's PushEvent, nothing else.
type Push struct {
	Repository string
	Ref        string
	Commit     string
}

// event is the push as plm's queue takes it, for every project its repository
// belongs to.
func (p Push) event() *plmv1.PushEvent {
	return &plmv1.PushEvent{RepositoryKey: p.Repository, Ref: p.Ref, CommitSha: p.Commit}
}

// queued names each job plm queued for a push, by project, for the log.
func queued(jobs []*plmv1.QueuedJob) string {
	named := make([]string, len(jobs))
	for i, job := range jobs {
		named[i] = "job " + job.GetId() + " of project " + job.GetProjectId()
	}
	return strings.Join(named, ", ")
}

var (
	// ErrNotAPush is a genuine delivery of another event, such as a ping.
	ErrNotAPush = errors.New("forge: not a push event")

	// ErrRefDeleted is a genuine push that deletes its ref.
	ErrRefDeleted = errors.New("forge: the push deletes its ref")

	// ErrUnverified is a delivery that does not prove it came from the hook.
	ErrUnverified = errors.New("forge: the delivery does not verify")

	// ErrMalformed is a delivery that verified and names no usable push.
	ErrMalformed = errors.New("forge: the delivery names no usable push")
)

// genuine is whether a delivery's outcome says it was signed by its hook.
func genuine(err error) bool {
	return err == nil || errors.Is(err, ErrNotAPush) || errors.Is(err, ErrRefDeleted) || errors.Is(err, ErrMalformed)
}

// Queue is plm's queue as forge hands it a push (plm.proto's QueueService): a push
// names no project, and plm queues it for every project its repository belongs to.
type Queue interface {
	Enqueue(ctx context.Context, push *plmv1.PushEvent) ([]*plmv1.QueuedJob, error)
}

// Reader reads a repository's branch heads with a deploy key: the half of a link's
// proof that says the key is installed, which takes admin on the repository, and
// how a push no webhook delivered is found (heads.go). A repository nothing is
// pushed to yet has no heads. A key the host turns away is git.Refused.
type Reader interface {
	Heads(ctx context.Context, key repokey.Key, deployKey string) ([]Push, error)
}

// Network is the forge nodes sharing the reads of the links' heads: this one, and the
// others discovery finds. Each repository is read by one of them (heads.go).
type Network interface {
	Self() string
	Peers() []rendezvous.Peer
}

// Streams is a git host's own push feed, for hosts with no signed webhook
// (Gerrit). A streamed push goes the way a verified delivery does.
type Streams interface {
	// Hosts is every forge host with a feed.
	Hosts() []string
	// Stream holds one subscription: ready once accepted, then emit per push (an error
	// for a claim the forge layer refused). It returns when ctx ends or the feed
	// breaks, and never reconnects.
	Stream(ctx context.Context, host string, ready func(), emit func(Push, error)) error
	// Heads is one repository's branch heads, as pushes.
	Heads(ctx context.Context, repository string) ([]Push, error)
}

// accepting is the hook as a delivery is verified against now: each repository
// under its secret, and under its previous one while the grace since the
// replacement lasts.
func (h Hook) accepting(now time.Time, grace time.Duration) Hook {
	out := Hook{Project: h.Project, Repositories: make([]HookRepository, 0, len(h.Repositories))}
	for _, r := range h.Repositories {
		out.Repositories = append(out.Repositories, HookRepository{Key: r.Key, Proven: r.Proven, Secret: r.Secret})
	}
	for _, r := range h.Repositories {
		if len(r.Previous) > 0 && now.Before(r.Replaced.Add(grace)) {
			out.Repositories = append(out.Repositories, HookRepository{Key: r.Key, Proven: r.Proven, Secret: r.Previous})
		}
	}
	return out
}

// signed reports whether any of the hook's repositories has a secret to verify a
// delivery with.
func (h Hook) signed() bool {
	for _, r := range h.Repositories {
		if len(r.Secret) > 0 {
			return true
		}
	}
	return false
}

// relinks is the hook as a delivery its relinks' new hooks signed is verified: each
// repository a relink waits on, under the relink's secret alone.
func (h Hook) relinks() Hook {
	out := Hook{Project: h.Project}
	for _, r := range h.Repositories {
		if len(r.Relink) > 0 {
			out.Repositories = append(out.Repositories, HookRepository{Key: r.Key, Proven: r.Proven, Secret: r.Relink, RelinkCredentials: r.RelinkCredentials})
		}
	}
	return out
}

// relinkOf names the credentials a relink of repository's link waits with.
func (h Hook) relinkOf(repository string) string {
	for _, r := range h.Repositories {
		if r.Key == repository {
			return r.RelinkCredentials
		}
	}
	return ""
}

// pending is whether repository's link is one forge has yet to prove.
func (h Hook) pending(repository string) bool {
	for _, r := range h.Repositories {
		if r.Key == repository {
			return !r.Proven
		}
	}
	return false
}
