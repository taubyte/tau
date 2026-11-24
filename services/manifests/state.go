// Package manifests holds compiled projects and is what the runtime reads on every
// invocation.
//
//	a user writes the v2 schema
//	  -> tcc compiles it
//	    -> the compiled object is published here
//	      -> the runtime reads it here, per resource and per environment
//
// Every runtime value that is not node configuration comes from that read.
//
// A compiled project is immutable and named by its content, so a reader may keep it
// forever. A pointer names the object one revision of one (project, environment)
// runs; the environment runs its newest pointer whose object has arrived.
//
// A publish refuses a revision not higher than the current one: a late publish cannot
// roll an environment back, and a rollback is an ordinary publish of the previous
// object under a new revision.
//
// The store is a CRDT that keeps the last write of each key, so nothing here is a key
// two publishes could write with different content. Every pointer and every claim on
// a name is a key of its own, and what is current is resolved on read:
//
//	p/<project>/<env>/<revision>/<object>              one revision's pointer, holding its names
//	h/<fqdn>/<project>/<env>/<revision>/<object>/<at>  one publish of it claiming fqdn at a time
//
// The revision and the time are zero-padded, so byte order is numeric order. The
// newest revision wins, the lowest object breaking a tie. Nothing written depends on
// what the publishing node could read: a pointer holds the names its publication
// declares, and a claim row the time of its own publish, so a retry on another node
// writes a row of its own rather than another value for one.
//
// A name belongs to the environments whose current pointer names it. An environment
// claimed it when the earliest claim row of its unbroken run of revisions naming it
// was made, and the earliest claimant owns it, the claimant breaking a tie. Once every
// row has arrived, every node names the same owner. A name frees when its owner's
// current revision drops it: nothing is written to release it.
//
// Storage and replication belong to the injected store; the bytes are tcc's output
// and this package does not parse them.
package manifests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/taubyte/tau/pkg/storekey"
)

var (
	ErrNoProject     = errors.New("manifests: a pointer with no project addresses nothing")
	ErrNoEnvironment = errors.New("manifests: a pointer with no environment addresses nothing")
	ErrEmptyObject   = errors.New("manifests: an empty compiled project is not a project")
	ErrNotPublished  = errors.New("manifests: nothing is published for this environment")
	ErrNoHost        = errors.New("manifests: nothing answers on this name")
	ErrNoObject      = errors.New("manifests: no such object")
	ErrStaleRevision = errors.New("manifests: a revision that does not move forward")
	ErrSeparator     = errors.New("manifests: a name may not contain the key separator")

	// ErrHostClaimed is a name another project already answers on. First claim
	// wins: otherwise an ordinary deploy could take another project's traffic.
	// Zone ownership is proved elsewhere, before a name is published. It is the
	// answer when the claim is already visible; two claims made at once on two nodes
	// both land, and the earlier one owns the name.
	ErrHostClaimed = errors.New("manifests: another project already answers on this name")

	// ErrMalformedPointer is a pointer row that is present and unreadable, distinct
	// from ErrNotPublished so a broken store is not reported as a 404.
	ErrMalformedPointer = errors.New("manifests: a pointer that cannot be read")
)

// ObjectID is the content address of a compiled project: the hex sha256 of its
// bytes.
type ObjectID string

// IDOf is the content address of these bytes.
func IDOf(compiled []byte) ObjectID {
	sum := sha256.Sum256(compiled)
	return ObjectID(hex.EncodeToString(sum[:]))
}

// Pointer is what one environment of one project currently runs.
type Pointer struct {
	// Object is the compiled project in force.
	Object ObjectID

	// Revision is the deploy counter. It only ever increases.
	Revision uint64

	// Hosts are the names the reader's destination answers on at this revision, as
	// the publisher spelled them: a generated one is complete only there.
	Hosts []string
}

// Store is the slice of persistence this package needs, declared here and as
// narrow as the use so every test below runs against a map.
//
// IT IS NOT A DATABASE INTERFACE. There is no query, no iteration and no
// transaction: a manifests node reads one pointer or one object at a time by an exact
// key, and anything wider would be a door this package does not need and a
// consumer would have to implement.
//
// GET SEPARATES "NOT THERE" FROM "COULD NOT LOOK". A store that answered both
// with a bare miss would make Resolve say "nothing is published" while the
// store was unreachable, and an environment that has been running for months
// would read as never deployed. Those two answers make a caller do opposite
// things, so they are two results.
//
// BOTH TAKE A CONTEXT because a production store is a replicated one on the
// other side of the swarm, and this is called from a request that has a
// deadline. A store call that could not be abandoned would outlive the request
// that wanted it.
type Store interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string) error

	// List is every key under a prefix, in any order. The key grammar puts a
	// project's pointers under one prefix so its deployments are one range scan.
	List(ctx context.Context, prefix string) ([]string, error)
}

// The separator may not appear in a name, and that is checked: otherwise project
// "a/prod", environment "prod" and project "a", environment "prod/prod" share a row.
const (
	sep           = "/"
	objectPrefix  = "o" + sep
	pointerPrefix = "p" + sep
	hostPrefix    = "h" + sep
)

// guarded is the injected store with the key grammar enforced on the way in.
// Keys are a fixed prefix plus outside text, and the stores clean keys with
// path.Clean, so ".." would escape the prefix:
//
//	hostKey("../p/victim/prod")  ->  "h/../p/victim/prod"  ->  /p/victim/prod
//
// No legitimate fqdn, project or environment holds such a segment.
type guarded struct{ Store }

func (g guarded) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := storekey.Canonical(key); err != nil {
		return nil, false, err
	}
	return g.Store.Get(ctx, key)
}

func (g guarded) Put(ctx context.Context, key string, value []byte) error {
	if err := storekey.Canonical(key); err != nil {
		return err
	}
	return g.Store.Put(ctx, key, value)
}

func (g guarded) Delete(ctx context.Context, key string) error {
	if err := storekey.Canonical(key); err != nil {
		return err
	}
	return g.Store.Delete(ctx, key)
}

// List checks the prefix without its trailing separator: "p/shop/" scopes the
// scan away from "p/shopX", and path.Clean would drop that slash.
func (g guarded) List(ctx context.Context, prefix string) ([]string, error) {
	if err := storekey.Canonical(strings.TrimSuffix(prefix, sep)); err != nil {
		return nil, err
	}
	return g.Store.List(ctx, prefix)
}

func objectKey(id ObjectID) string { return objectPrefix + string(id) }

func pointerKey(project, environment string, revision uint64, id ObjectID) string {
	return pointersOf(project, environment) + revisionSegment(revision) + sep + string(id)
}

func pointersOf(project, environment string) string {
	return pointerPrefix + project + sep + environment + sep
}

// claimKey is one publish of one revision of one environment answering on a name.
func claimKey(fqdn, project, environment string, revision uint64, id ObjectID, at uint64) string {
	return claimsOn(fqdn) + project + sep + environment + sep + revisionSegment(revision) + sep + string(id) + sep + revisionSegment(at)
}

func claimsOn(fqdn string) string { return hostPrefix + fqdn + sep }

// CanonicalHost is a name as every claim, lookup and cache keys it: trimmed,
// lowercased and without the root's trailing dot, so "Shop.Example.com." and
// "shop.example.com" are one name, as they are to DNS.
func CanonicalHost(fqdn string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(fqdn)), ".")
}

// Clock is when a claim is made. A claim's time orders it against others' claims, so
// two nodes whose clocks disagree order two claims made close together by those
// clocks; every node still orders the same rows the same way.
type Clock interface{ Now() time.Time }

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// State holds compiled projects and what each environment points at.
type State struct {
	store Store
	clock Clock
	kept  Kept

	// mu orders the publishes this process makes, so its checks of the current
	// revision and of a name's owner give a clear refusal. Another node publishes
	// outside it, which the key layout makes safe.
	mu sync.Mutex
}

// New builds a manifests node over a store.
func NewState(opts ...StateOption) (*State, error) {
	var o stateOptions
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, err
		}
	}
	if o.store == nil {
		return nil, errors.New("manifests: no store to publish into")
	}
	clock := o.clock
	if clock == nil {
		clock = wallClock{}
	}
	return &State{store: guarded{o.store}, clock: clock, kept: o.kept}, nil
}

// StateOption configures a State.
type StateOption func(*stateOptions) error

type stateOptions struct {
	store Store
	clock Clock
	kept  Kept
}

// WithStore is where objects and pointers live. Required.
func WithStore(s Store) StateOption {
	return func(o *stateOptions) error {
		if s == nil {
			return errors.New("manifests: no store to publish into")
		}
		o.store = s
		return nil
	}
}

// WithKept is how many revisions of a deployment are kept; a publish prunes the
// rest. Without it every revision is kept.
func WithKept(k Kept) StateOption {
	return func(o *stateOptions) error {
		if k == nil {
			return errors.New("manifests: no count of revisions to keep")
		}
		o.kept = k
		return nil
	}
}

// WithClock is when claims are made. The wall clock by default.
func WithClock(c Clock) StateOption {
	return func(o *stateOptions) error {
		if c == nil {
			return errors.New("manifests: no clock to claim by")
		}
		o.clock = c
		return nil
	}
}

// Publish stores a compiled project and points an environment at it. The object
// goes first, so a reader that sees a pointer can always fetch what it names.
func (r *State) Publish(ctx context.Context, p Publication) (ObjectID, error) {
	if err := checkName(p.Project, ErrNoProject); err != nil {
		return "", err
	}
	if err := checkName(p.Environment, ErrNoEnvironment); err != nil {
		return "", err
	}
	if len(p.Compiled) == 0 {
		return "", ErrEmptyObject
	}

	hosts, err := canonicalHosts(p.Hosts)
	if err != nil {
		return "", err
	}
	for _, v := range p.Views {
		if _, err := canonicalHosts(v.Hosts); err != nil {
			return "", err
		}
	}

	project, environment, revision, compiled := p.Project, p.Environment, p.Revision, p.Compiled
	id := IDOf(compiled)

	r.mu.Lock()
	defer r.mu.Unlock()

	// A malformed pointer does not block a publish: writing is where it gets fixed,
	// and the incoming revision has nothing to compare against.
	current, ok, err := r.pointer(ctx, project, environment)
	if err != nil && !errors.Is(err, ErrMalformedPointer) {
		return "", err
	}
	if ok && revision <= current.Revision {
		return "", fmt.Errorf("%w: %s/%s holds %d, was offered %d",
			ErrStaleRevision, project, environment, current.Revision, revision)
	}

	// Every name is checked before anything is written, so a refusal takes no names
	// and leaves the environment on its current revision.
	for _, h := range hosts {
		c, found, err := r.owner(ctx, h)
		if err != nil {
			return "", err
		}
		if found && (c.project != project || c.environment != environment) {
			return "", fmt.Errorf("%w: %s is %s/%s's", ErrHostClaimed, h, c.project, c.environment)
		}
	}
	now := uint64(max(r.clock.Now().UnixNano(), 0))
	d := Deployment{Project: project, Environment: environment}
	at := make(map[string]uint64, len(hosts))
	for _, h := range hosts {
		since, held, err := r.since(ctx, h, d)
		if err != nil {
			return "", err
		}
		if !held {
			since = now
		}
		at[h] = since
	}

	// The object first. Writing the same object twice is free and idempotent:
	// its key is its content.
	if err := r.store.Put(ctx, objectKey(id), compiled); err != nil {
		return "", fmt.Errorf("manifests: storing the compiled project: %w", err)
	}
	// The names before the pointer, so a deploy does not take effect for some requests
	// and not others: a claim counts once the pointer it names is current.
	for _, h := range hosts {
		if err := r.store.Put(ctx, claimKey(h, project, environment, revision, id, at[h]), nil); err != nil {
			return "", fmt.Errorf("manifests: claiming %s: %w", h, err)
		}
	}
	// The views before the pointer too, so its destinations can read the revision.
	if err := r.publishViews(ctx, p, id); err != nil {
		return "", err
	}

	if err := r.store.Put(ctx, pointerKey(project, environment, revision, id), []byte(strings.Join(hosts, hostSep))); err != nil {
		return "", fmt.Errorf("manifests: moving %s/%s: %w", project, environment, err)
	}
	// The publish is made; pruning what it leaves behind is not part of it, and a
	// prune that fails is done by the next publish.
	if r.kept != nil {
		keep, err := r.kept.Kept(ctx)
		if err == nil {
			err = r.prune(ctx, project, environment, keep)
		}
		if err != nil {
			logger.Warnf("pruning %s/%s: %v", project, environment, err)
		}
	}
	return id, nil
}

// canonicalHosts is the names a publish declares, canonical, without blanks or
// repeats, sorted.
func canonicalHosts(hosts []string) ([]string, error) {
	set := map[string]bool{}
	for _, h := range hosts {
		h = CanonicalHost(h)
		if h == "" {
			continue
		}
		if strings.Contains(h, sep) {
			return nil, fmt.Errorf("%w: host %q", ErrSeparator, h)
		}
		set[h] = true
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	return out, nil
}

// ResolveHost is the read a gateway makes: whose is this name. It is
// case-insensitive, as DNS is.
func (r *State) ResolveHost(ctx context.Context, fqdn string) (project, environment string, err error) {
	fqdn = CanonicalHost(fqdn)
	if fqdn == "" || strings.Contains(fqdn, sep) {
		return "", "", fmt.Errorf("%w: %q", ErrNoHost, fqdn)
	}
	c, found, err := r.owner(ctx, fqdn)
	if err != nil {
		return "", "", err
	}
	if !found {
		return "", "", fmt.Errorf("%w: %s", ErrNoHost, fqdn)
	}
	return c.project, c.environment, nil
}

// hostSep separates the names a pointer holds.
const hostSep = "\n"

// holder is an environment answering on a name, and since when.
type holder struct {
	project, environment string
	at                   uint64
}

func (c holder) before(o holder) bool {
	if c.at != o.at {
		return c.at < o.at
	}
	if c.project != o.project {
		return c.project < o.project
	}
	return c.environment < o.environment
}

// claimRow is one claim row: which revision made it, and when.
type claimRow struct {
	revision uint64
	id       ObjectID
	at       uint64
}

var errClaimInTransit = errors.New("manifests: a claim whose rows have not all arrived")

// owner is whose a name is: of the environments whose current pointer names it, the
// earliest claim, then the lowest claimant. Every node computes it from the same rows.
//
// A claimant whose pointer cannot be read claims nothing, unless one of its claims is
// no later than the owner's: then it may be the owner, and answering for another
// project would be worse than failing.
func (r *State) owner(ctx context.Context, fqdn string) (holder, bool, error) {
	prefix := claimsOn(fqdn)
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return holder{}, false, fmt.Errorf("manifests: reading the claims on %s: %w", fqdn, err)
	}
	rows := map[Deployment][]claimRow{}
	for _, key := range keys {
		// Cut wherever the prefix is: a store answers with its own normalised key.
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		d, c, ok := parseClaim(rest)
		if ok {
			rows[d] = append(rows[d], c)
		}
	}

	var (
		best, broken holder
		found        bool
		unreadable   error
	)
	for d, held := range rows {
		at, claims, err := r.claimedSince(ctx, fqdn, d, held)
		if errors.Is(err, ErrMalformedPointer) {
			c := holder{project: d.Project, environment: d.Environment, at: earliest(held)}
			if unreadable == nil || c.before(broken) {
				broken, unreadable = c, err
			}
			continue
		}
		if err != nil {
			return holder{}, false, err
		}
		if !claims {
			continue
		}
		c := holder{project: d.Project, environment: d.Environment, at: at}
		if !found || c.before(best) {
			best, found = c, true
		}
	}
	if unreadable != nil && (!found || broken.before(best)) {
		return holder{}, false, unreadable
	}
	return best, found, nil
}

// parseClaim reads `<project>/<env>/<revision>/<object>/<at>`.
func parseClaim(rest string) (Deployment, claimRow, bool) {
	parts := strings.Split(rest, sep)
	if len(parts) != 5 || parts[0] == "" || parts[1] == "" || parts[3] == "" ||
		len(parts[2]) != revisionWidth || len(parts[4]) != revisionWidth {
		return Deployment{}, claimRow{}, false
	}
	rev, err := strconv.ParseUint(parts[2], 10, 64)
	if err != nil {
		return Deployment{}, claimRow{}, false
	}
	at, err := strconv.ParseUint(parts[4], 10, 64)
	if err != nil {
		return Deployment{}, claimRow{}, false
	}
	return Deployment{Project: parts[0], Environment: parts[1]}, claimRow{revision: rev, id: ObjectID(parts[3]), at: at}, true
}

func earliest(held []claimRow) uint64 {
	at := held[0].at
	for _, c := range held[1:] {
		at = min(at, c.at)
	}
	return at
}

// claimedSince is when an environment's current claim on a name was made: the
// earliest claim row of the unbroken run of its revisions, newest first and ending at
// the current one, whose pointers name it. A revision whose claim row has not arrived
// is read from its pointer, which holds its names, so a pointer seen before its
// claims neither frees the name nor moves its claim.
func (r *State) claimedSince(ctx context.Context, fqdn string, d Deployment, held []claimRow) (uint64, bool, error) {
	entries, current, err := r.current(ctx, d.Project, d.Environment)
	if err != nil || current < 0 {
		return 0, false, err
	}
	rowsOf := make(map[entry]uint64, len(held))
	for _, c := range held {
		e := entry{revision: c.revision, id: c.id}
		if at, ok := rowsOf[e]; !ok || c.at < at {
			rowsOf[e] = c.at
		}
	}

	var (
		at       uint64
		dated    bool
		previous uint64
	)
	for i, e := range entries[current:] {
		if i > 0 && e.revision == previous {
			continue
		}
		previous = e.revision
		if t, rowed := rowsOf[e]; rowed {
			if !dated || t < at {
				at, dated = t, true
			}
			continue
		}
		names, err := r.names(ctx, d, e, fqdn)
		if err != nil {
			return 0, false, err
		}
		if !names {
			if i == 0 {
				return 0, false, nil
			}
			break
		}
	}
	if !dated {
		return 0, false, fmt.Errorf("%w: %s/%s names %s", errClaimInTransit, d.Project, d.Environment, fqdn)
	}
	return at, true, nil
}

// names says whether a revision's pointer holds a name.
func (r *State) names(ctx context.Context, d Deployment, e entry, fqdn string) (bool, error) {
	hosts, err := r.pointerHosts(ctx, d, e)
	return slices.Contains(hosts, fqdn), err
}

// pointerHosts is the names a revision's pointer holds. A pointer listed and gone is
// an error, not a revision without names.
func (r *State) pointerHosts(ctx context.Context, d Deployment, e entry) ([]string, error) {
	b, found, err := r.store.Get(ctx, pointerKey(d.Project, d.Environment, e.revision, e.id))
	if err != nil {
		return nil, fmt.Errorf("manifests: reading %s/%s: %w", d.Project, d.Environment, err)
	}
	if !found {
		return nil, fmt.Errorf("%w: %s/%s's pointer was listed and is gone", ErrMalformedPointer, d.Project, d.Environment)
	}
	if len(b) == 0 {
		return nil, nil
	}
	return strings.Split(string(b), hostSep), nil
}

// Publication is one publish.
type Publication struct {
	Project     string
	Environment string
	Revision    uint64

	// Compiled is tcc's output, opaque here.
	Compiled []byte

	// Hosts are the fully-qualified names this environment answers on. Manifests
	// does not derive them: that needs the vocabulary and the cloud's fqdn.
	Hosts []string

	// Views is the object each destination holds of this revision, opaque here as
	// Compiled is. Nil is a publication nobody cut: every destination reads the whole
	// object. An empty, non-nil list is a deployment cut for no destination at all.
	Views []View
}

// Resolve is the read the runtime makes: what does this environment run, and under
// which revision. It returns the pointer, since the object it names is immutable.
func (r *State) Resolve(ctx context.Context, project, environment string) (Pointer, error) {
	if err := checkName(project, ErrNoProject); err != nil {
		return Pointer{}, err
	}
	if err := checkName(environment, ErrNoEnvironment); err != nil {
		return Pointer{}, err
	}
	p, ok, err := r.pointer(ctx, project, environment)
	if err != nil {
		return Pointer{}, err
	}
	if !ok {
		return Pointer{}, fmt.Errorf("%w: %s/%s", ErrNotPublished, project, environment)
	}
	return p, nil
}

// Environments is every deployment of a project that has ever been published,
// sorted. A code build asks it first: which deployments a branch feeds is in the
// compiled object, which is read through a deployment name. A project nobody has
// published is an empty list.
func (r *State) Environments(ctx context.Context, project string) ([]string, error) {
	// An empty project is the caller's mistake, not ErrMalformedPointer's data loss.
	if project == "" {
		return nil, ErrNoProject
	}
	if strings.Contains(project, sep) {
		return nil, fmt.Errorf("%w: project %q", ErrSeparator, project)
	}

	prefix := pointerPrefix + project + sep
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("manifests: listing %s's deployments: %w", project, err)
	}

	seen := map[string]bool{}
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		// Cut wherever the prefix is: a store answers with its own normalised key
		// (`/p/shop/prod/...`), which a front-anchored trim would miss.
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		parts := strings.Split(rest, sep)
		if len(parts) != 3 || parts[0] == "" || seen[parts[0]] {
			continue
		}
		seen[parts[0]] = true
		out = append(out, parts[0])
	}
	sort.Strings(out)
	return out, nil
}

// Object is one compiled project by its content address.
func (r *State) Object(ctx context.Context, id ObjectID) ([]byte, error) {
	if id == "" {
		return nil, ErrNoObject
	}
	b, ok, err := r.store.Get(ctx, objectKey(id))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoObject, id)
	}
	return b, nil
}

// pointer is what an environment runs: its newest pointer whose object has arrived,
// since replication delivers rows in any order. Rows present and none of them
// readable are an ERROR and not a miss: that is a corrupted deploy, and answering
// "not published" would send the caller to redeploy over a store that is broken
// underneath.
func (r *State) pointer(ctx context.Context, project, environment string) (Pointer, bool, error) {
	entries, i, err := r.current(ctx, project, environment)
	if err != nil || i < 0 {
		return Pointer{}, false, err
	}
	d := Deployment{Project: project, Environment: environment}
	hosts, err := r.pointerHosts(ctx, d, entries[i])
	if err != nil {
		return Pointer{}, false, err
	}
	return Pointer{Object: entries[i].id, Revision: entries[i].revision, Hosts: hosts}, true, nil
}

// current is an environment's pointers in entriesUnder's order, and the index of the
// one it runs, -1 when none has arrived.
func (r *State) current(ctx context.Context, project, environment string) ([]entry, int, error) {
	entries, listed, err := r.listEntries(ctx, pointersOf(project, environment))
	if err != nil {
		return nil, -1, fmt.Errorf("manifests: reading %s/%s: %w", project, environment, err)
	}
	if len(entries) == 0 && listed > 0 {
		return nil, -1, fmt.Errorf("%w: none of %s/%s's %d rows is one", ErrMalformedPointer, project, environment, listed)
	}
	for i, e := range entries {
		arrived, err := r.has(ctx, e.id)
		if err != nil {
			return nil, -1, fmt.Errorf("manifests: reading %s/%s: %w", project, environment, err)
		}
		if arrived {
			return entries, i, nil
		}
	}
	return entries, -1, nil
}

func checkName(s string, empty error) error {
	if s == "" {
		return empty
	}
	if strings.Contains(s, sep) {
		return fmt.Errorf("%w: %q", ErrSeparator, s)
	}
	return nil
}

// MemStore is an in-memory Store, for tests and for a single-node development
// manifests. It is safe for concurrent use.
type MemStore struct {
	mu sync.RWMutex
	m  map[string][]byte
}

func NewMemStore() *MemStore { return &MemStore{m: map[string][]byte{}} }

func (s *MemStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.m[key]
	if !ok {
		return nil, false, nil
	}
	return append([]byte(nil), v...), true, nil
}

func (s *MemStore) List(_ context.Context, prefix string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var out []string
	for k := range s.m {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (s *MemStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, key)
	return nil
}

func (s *MemStore) Put(_ context.Context, key string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[key] = append([]byte(nil), value...)
	return nil
}

// Keys is every key held, sorted.
func (s *MemStore) Keys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
