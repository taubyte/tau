package secrets

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv2 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2"
)

var logger = logging.Logger("tau.secrets")

const (
	defaultHotFor  = 10 * time.Minute
	defaultHoldFor = time.Minute
	defaultEvery   = time.Hour
	defaultGrace   = 10 * time.Minute

	// probeBack is how many versions older than the newest a rotation looks for to
	// delete: past the keyring's own limit, so none is left behind.
	probeBack = 8
)

// Clock is where Secrets reads the time.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// Option configures Secrets.
type Option func(*options) error

type options struct {
	hotFor, holdFor, every, grace time.Duration
	clock                         Clock
}

// WithHotFor is how long a key stays in memory after its last use.
func WithHotFor(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a key stays hot for a positive time")
		}
		o.hotFor = d
		return nil
	}
}

// WithHoldFor is how much longer a key past its time stays while the keyring's raft
// is not healthy, before asking again: time for the cluster to recover, while the
// key may be all there is to open the secrets with.
func WithHoldFor(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a key is held for a positive time")
		}
		o.holdFor = d
		return nil
	}
}

// WithRotationEvery is how often Secrets looks for keys to rotate.
func WithRotationEvery(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("rotation is looked for every positive time")
		}
		o.every = d
		return nil
	}
}

// WithGrace is how long after a rotation the old key stays in the keyring, for a
// writer that read the newest version just before it changed.
func WithGrace(d time.Duration) Option {
	return func(o *options) error {
		if d < 0 {
			return errors.New("a grace cannot be negative")
		}
		o.grace = d
		return nil
	}
}

func withClock(c Clock) Option {
	return func(o *options) error {
		o.clock = c
		return nil
	}
}

// Secrets is a service's secrets, kept sealed in its own Store under symmetric keys
// it names as its own architecture needs, which live in the keyring.
type Secrets struct {
	owner string
	store Store
	kr    *keyringClient
	clock Clock

	hotFor, holdFor, every, grace time.Duration

	mu  sync.Mutex
	hot map[string]*hotKey

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// hotKey is a key held in memory.
type hotKey struct {
	key  []byte
	used time.Time
	// held is how long it stays past its time, while the keyring's raft is down.
	held time.Time
}

// New is owner's secrets in store, their keys in the keyring nodes reaches. It
// starts looking for keys to rotate and keys to forget; Close stops it.
func New(nodes Nodes, store Store, owner string, opts ...Option) (*Secrets, error) {
	if owner == "" || strings.Contains(owner, "/") {
		return nil, fmt.Errorf("%w: owner %q", ErrInvalid, owner)
	}
	o := options{hotFor: defaultHotFor, holdFor: defaultHoldFor, every: defaultEvery, grace: defaultGrace, clock: systemClock{}}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, fmt.Errorf("secrets: %w", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Secrets{
		owner: owner, store: store, kr: newKeyringClient(nodes), clock: o.clock,
		hotFor: o.hotFor, holdFor: o.holdFor, every: o.every, grace: o.grace,
		hot: map[string]*hotKey{}, ctx: ctx, cancel: cancel,
	}
	s.wg.Add(2)
	go s.forgetting()
	go s.rotating()
	return s, nil
}

// Close stops the background work and forgets every hot key.
func (s *Secrets) Close() error {
	s.cancel()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, h := range s.hot {
		clear(h.key)
		delete(s.hot, name)
	}
	return nil
}

func (s *Secrets) ref(key string) (*keyringv2.KeyRef, error) {
	name, err := keyName(key)
	if err != nil {
		return nil, err
	}
	return &keyringv2.KeyRef{Owner: s.owner, Name: name}, nil
}

func keyOfRef(ref *keyringv2.KeyRef) string { return strings.Join(ref.GetName(), "/") }

func hotName(key string, version uint64) string {
	return key + "#" + strconv.FormatUint(version, 10)
}

// Set seals value under the newest version of key, the service's own name for the
// key that seals it, and keeps it as name.
func (s *Secrets) Set(ctx context.Context, key, name string, value []byte) error {
	if name == "" {
		return ErrInvalid
	}
	ref, err := s.ref(key)
	if err != nil {
		return err
	}
	sk, sym, err := s.current(ctx, ref)
	if err != nil {
		return err
	}
	defer clear(sym)
	sealed, err := s.seal(name, sk, sym, value)
	if err != nil {
		return err
	}
	return s.store.Put(ctx, name, sealed)
}

// Get opens a secret with the key and version it was sealed under.
func (s *Secrets) Get(ctx context.Context, name string) ([]byte, error) {
	if name == "" {
		return nil, ErrInvalid
	}
	raw, err := s.store.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	return s.open(ctx, name, raw)
}

// Delete removes a secret.
func (s *Secrets) Delete(ctx context.Context, name string) error {
	if name == "" {
		return ErrInvalid
	}
	return s.store.Delete(ctx, name)
}

// List is the names of the secrets starting with prefix.
func (s *Secrets) List(ctx context.Context, prefix string) ([]string, error) {
	return s.store.List(ctx, prefix)
}

// valueAAD binds a sealed secret to its owner and name, and to the key, version and
// ring it was sealed under, so it opens nowhere else.
func valueAAD(owner, name string, sk *keyringv2.StoredKey) []byte {
	return []byte("tau/secrets/value/v2\x00" + owner + "\x00" + name + "\x00" + keyOfRef(sk.GetRef()) + "\x00" + strconv.FormatUint(sk.GetVersion(), 10) + "\x00" + sk.GetRing())
}

func (s *Secrets) seal(name string, sk *keyringv2.StoredKey, sym, value []byte) ([]byte, error) {
	nonce, ciphertext, err := seal(sym, value, valueAAD(s.owner, name, sk))
	if err != nil {
		return nil, err
	}
	return (&keyringv2.Sealed{Key: sk.GetRef(), Version: sk.GetVersion(), Ring: sk.GetRing(), Nonce: nonce, Ciphertext: ciphertext}).MarshalVT()
}

// sealed reads a secret's sealed bytes, refusing one sealed under another owner's key.
func (s *Secrets) sealed(raw []byte) (*keyringv2.Sealed, error) {
	sealed := new(keyringv2.Sealed)
	if err := codec.DecodeNonEmpty(raw, sealed); err != nil {
		return nil, fmt.Errorf("secrets: a sealed secret: %w", err)
	}
	if sealed.GetKey().GetOwner() != s.owner || len(sealed.GetKey().GetName()) == 0 {
		return nil, errors.New("secrets: a secret sealed under a key that is not this service's")
	}
	return sealed, nil
}

func (s *Secrets) open(ctx context.Context, name string, raw []byte) ([]byte, error) {
	sealed, err := s.sealed(raw)
	if err != nil {
		return nil, err
	}
	sym, err := s.keyAt(ctx, sealed.GetKey(), sealed.GetVersion())
	if err != nil {
		return nil, err
	}
	defer clear(sym)
	sk := &keyringv2.StoredKey{Ref: sealed.GetKey(), Version: sealed.GetVersion(), Ring: sealed.GetRing()}
	return unseal(sym, sealed.GetNonce(), sealed.GetCiphertext(), valueAAD(s.owner, name, sk))
}

// current is a key's newest version, asked of the keyring on every write so a
// writer takes up a rotation as soon as it lands; made and stored when there is none.
func (s *Secrets) current(ctx context.Context, ref *keyringv2.KeyRef) (*keyringv2.StoredKey, []byte, error) {
	sk, err := s.kr.key(ctx, ref, 0)
	switch {
	case errors.Is(err, errNoKey):
		return s.mint(ctx, ref)
	case err != nil:
		return nil, nil, err
	}
	sym, err := s.keyOf(ctx, sk)
	return sk, sym, err
}

// mint makes a new version of a key and stores it in the best ring on offer. A
// version another node stored moments before is the one kept, and used here too.
//
// Every key handed out is the caller's own copy, cleared by the caller: the one in
// memory is cleared when it is forgotten, never under a caller still using it.
func (s *Secrets) mint(ctx context.Context, ref *keyringv2.KeyRef) (*keyringv2.StoredKey, []byte, error) {
	sym, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	sk, kept, err := s.kr.store(ctx, ref, sym)
	if err != nil {
		clear(sym)
		return nil, nil, err
	}
	if subtle.ConstantTimeCompare(sym, kept) != 1 {
		clear(sym)
	}
	s.keep(ref, sk.GetVersion(), kept)
	return sk, bytes.Clone(kept), nil
}

// keyAt is one version of a key: hot, or opened from its ring.
func (s *Secrets) keyAt(ctx context.Context, ref *keyringv2.KeyRef, version uint64) ([]byte, error) {
	if sym, ok := s.hotKey(ref, version); ok {
		return sym, nil
	}
	sk, err := s.kr.key(ctx, ref, version)
	if err != nil {
		return nil, err
	}
	return s.keyOf(ctx, sk)
}

func (s *Secrets) keyOf(ctx context.Context, sk *keyringv2.StoredKey) ([]byte, error) {
	if sym, ok := s.hotKey(sk.GetRef(), sk.GetVersion()); ok {
		return sym, nil
	}
	sym, err := s.kr.open(ctx, sk)
	if err != nil {
		return nil, err
	}
	s.keep(sk.GetRef(), sk.GetVersion(), sym)
	return bytes.Clone(sym), nil
}

func (s *Secrets) hotKey(ref *keyringv2.KeyRef, version uint64) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hot[hotName(keyOfRef(ref), version)]
	if !ok {
		return nil, false
	}
	h.used = s.clock.Now()
	return bytes.Clone(h.key), true
}

func (s *Secrets) keep(ref *keyringv2.KeyRef, version uint64, sym []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hot[hotName(keyOfRef(ref), version)] = &hotKey{key: sym, used: s.clock.Now()}
}

func (s *Secrets) forget(ref *keyringv2.KeyRef, version uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := hotName(keyOfRef(ref), version)
	if h, ok := s.hot[name]; ok {
		clear(h.key)
		delete(s.hot, name)
	}
}

// forgetting drops keys past their time. Before dropping one it asks whether the
// keyring's raft is healthy; while it is not, the key is held longer, since it may
// be the only way to its secrets until the cluster recovers.
func (s *Secrets) forgetting() {
	defer s.wg.Done()
	tick := time.NewTicker(min(s.hotFor, s.holdFor) / 2)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
		}
		s.forgetIdle(s.ctx)
	}
}

func (s *Secrets) forgetIdle(ctx context.Context) {
	now := s.clock.Now()
	s.mu.Lock()
	var due []string
	for name, h := range s.hot {
		if now.Sub(h.used) >= s.hotFor && !now.Before(h.held) {
			due = append(due, name)
		}
	}
	s.mu.Unlock()
	if len(due) == 0 {
		return
	}
	healthy := s.kr.healthy(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range due {
		h, ok := s.hot[name]
		if !ok {
			continue
		}
		if !healthy {
			h.held = now.Add(s.holdFor)
			continue
		}
		clear(h.key)
		delete(s.hot, name)
	}
}

// rotating looks for keys to rotate every interval.
func (s *Secrets) rotating() {
	defer s.wg.Done()
	tick := time.NewTicker(s.every)
	defer tick.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
		}
		if err := s.Rotate(s.ctx); err != nil && s.ctx.Err() == nil {
			logger.Errorf("%s: rotating: %s", s.owner, err)
		}
	}
}

// sealedSecret is one secret as it is kept: its name, its bytes, and what they say
// it is sealed under.
type sealedSecret struct {
	name   string
	raw    []byte
	sealed *keyringv2.Sealed
}

// Rotate moves every key the service's secrets are sealed under that is due -- the
// best ring on offer is newer than its newest version's -- to a new version in that
// ring, re-encrypts the secrets sealed under an older version, and deletes the old
// versions from the keyring once nothing uses them and their grace is over. A
// rotation another node of the service just made is the one taken up.
func (s *Secrets) Rotate(ctx context.Context) error {
	all, err := s.secrets(ctx)
	if err != nil {
		return err
	}
	byKey := map[string][]sealedSecret{}
	refs := map[string]*keyringv2.KeyRef{}
	for _, sec := range all {
		k := keyOfRef(sec.sealed.GetKey())
		byKey[k] = append(byKey[k], sec)
		refs[k] = sec.sealed.GetKey()
	}
	var failures []error
	for k, secs := range byKey {
		if err := s.rotate(ctx, refs[k], secs); err != nil {
			failures = append(failures, fmt.Errorf("key %s: %w", k, err))
		}
	}
	return errors.Join(failures...)
}

// secrets is every secret the store keeps, read.
func (s *Secrets) secrets(ctx context.Context) ([]sealedSecret, error) {
	names, err := s.store.List(ctx, "")
	if err != nil {
		return nil, err
	}
	out := make([]sealedSecret, 0, len(names))
	var failures []error
	for _, name := range names {
		raw, err := s.store.Get(ctx, name)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		sealed, err := s.sealed(raw)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
			continue
		}
		out = append(out, sealedSecret{name: name, raw: raw, sealed: sealed})
	}
	return out, errors.Join(failures...)
}

// rotate moves one key on, when it is due and its last rotation is finished.
//
// A KEY IS NEVER ROTATED AGAIN WHILE A SECRET IS STILL SEALED UNDER AN OLDER
// VERSION. The keyring keeps a bounded number of versions and drops the oldest past
// it; rotating on regardless, while one secret's re-encryption keeps being refused,
// would push the version it is sealed under off the end. Finishing first keeps at
// most two versions in use.
func (s *Secrets) rotate(ctx context.Context, ref *keyringv2.KeyRef, secs []sealedSecret) error {
	sk, err := s.kr.key(ctx, ref, 0)
	if err != nil {
		return err
	}
	due, err := s.due(ctx, sk)
	if err != nil {
		return err
	}
	pending := slices.ContainsFunc(secs, func(sec sealedSecret) bool { return sec.sealed.GetVersion() < sk.GetVersion() })
	sym, err := s.keyOf(ctx, sk)
	if err != nil {
		return err
	}
	if due && !pending {
		clear(sym)
		if sk, sym, err = s.mint(ctx, ref); err != nil {
			return err
		}
	}
	defer clear(sym)
	used := map[uint64]bool{}
	var failures []error
	for _, sec := range secs {
		if sec.sealed.GetVersion() >= sk.GetVersion() {
			used[sec.sealed.GetVersion()] = true
			continue
		}
		moved, err := s.reseal(ctx, sec, sk, sym)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", sec.name, err))
		}
		if !moved {
			used[sec.sealed.GetVersion()] = true
		}
	}
	return errors.Join(append(failures, s.dropOld(ctx, sk, used))...)
}

// due is whether the best ring on offer is newer than the one sk is encrypted to.
func (s *Secrets) due(ctx context.Context, sk *keyringv2.StoredKey) (bool, error) {
	rings, err := s.kr.offered(ctx)
	if err != nil {
		return false, err
	}
	ring, err := s.kr.ring(ctx, sk.GetRing())
	if err != nil {
		return false, err
	}
	return best(rings).GetEpoch() > ring.GetEpoch(), nil
}

// reseal moves one secret to sk's key through Replace, so a value set meanwhile is
// never overwritten. moved is false when it was not: the version it was read under
// may still be in use, and the next pass sees what is there now.
func (s *Secrets) reseal(ctx context.Context, sec sealedSecret, sk *keyringv2.StoredKey, sym []byte) (moved bool, err error) {
	value, err := s.open(ctx, sec.name, sec.raw)
	if err != nil {
		return false, err
	}
	defer clear(value)
	again, err := s.seal(sec.name, sk, sym, value)
	if err != nil {
		return false, err
	}
	switch err := s.store.Replace(ctx, sec.name, sec.raw, again); {
	case errors.Is(err, ErrChanged):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// dropOld deletes a key's versions older than sk from the keyring and from memory,
// once sk's grace is over, but none a secret is still sealed under.
func (s *Secrets) dropOld(ctx context.Context, sk *keyringv2.StoredKey, used map[uint64]bool) error {
	if s.clock.Now().Sub(time.Unix(0, sk.GetStoredAt())) < s.grace {
		return nil
	}
	ref := sk.GetRef()
	var failures []error
	for v := sk.GetVersion() - 1; v >= 1 && v+probeBack >= sk.GetVersion(); v-- {
		if used[v] {
			continue
		}
		if _, err := s.kr.key(ctx, ref, v); err != nil {
			if !errors.Is(err, errNoKey) {
				failures = append(failures, err)
			}
			continue
		}
		if err := s.kr.delete(ctx, ref, v); err != nil {
			failures = append(failures, err)
			continue
		}
		s.forget(ref, v)
	}
	return errors.Join(failures...)
}
