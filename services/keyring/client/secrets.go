package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

var logger = logging.Logger("tau.secrets")

const (
	defaultHotFor  = 10 * time.Minute
	defaultHoldFor = time.Minute
	defaultEvery   = time.Hour
)

// Clock is where Secrets reads the time.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// SecretsOption configures Secrets.
type SecretsOption func(*options) error

type options struct {
	hotFor, holdFor, every time.Duration
	clock                  Clock
	genesis                bool
}

// WithHotFor is how long a key, and a secret opened with it, stays in memory after
// its last use. A key used from memory reaches the keyring again once every
// hotFor, so the keyring sees it used.
func WithHotFor(d time.Duration) SecretsOption {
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
// key may be all there is to open the secrets with. It is also how soon a rotation
// tries again to move secrets off the genesis ring.
func WithHoldFor(d time.Duration) SecretsOption {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("a key is held for a positive time")
		}
		o.holdFor = d
		return nil
	}
}

// WithRotationEvery is how often Secrets looks for keys to rotate.
func WithRotationEvery(d time.Duration) SecretsOption {
	return func(o *options) error {
		if d <= 0 {
			return errors.New("rotation is looked for every positive time")
		}
		o.every = d
		return nil
	}
}

// WithGenesisFallback lets a key be encrypted to the keyring's genesis ring when no
// ring of it can keep one: before its first ring, or while its raft has no leader.
// For the cloud's own secrets only, never a project's: what is sealed under the
// genesis ring is transient, counted by Transient, and moved to a ring of the
// keyring by the first rotation that can.
func WithGenesisFallback() SecretsOption {
	return func(o *options) error {
		o.genesis = true
		return nil
	}
}

func withClock(c Clock) SecretsOption {
	return func(o *options) error {
		o.clock = c
		return nil
	}
}

// Secrets is a service's secrets, kept sealed in its own Store under symmetric keys
// it names as its own architecture needs, which live in the keyring.
type Secrets struct {
	owner   string
	store   Store
	kr      *Client
	clock   Clock
	genesis bool

	hotFor, holdFor, every time.Duration

	mu  sync.Mutex
	hot map[string]*hotKey
	// values is each secret opened, beside the sealed record it was opened from.
	values map[string]*heldValue
	// transient is each key's genesis key in use while the keyring cannot keep one.
	transient map[string]*keyringv1.StoredKey
	// unreleased is each copy this node's rotation moved secrets off and has not
	// released yet, by the name it is held under; every pass rotating its key tries
	// again. One of a key no secret is under any more waits for its expiry.
	unreleased map[string]*keyringv1.StoredKey

	// rotation serialises rotation passes; counted is what the last one left on
	// the genesis ring; nudge asks for a pass now.
	rotation sync.Mutex
	counted  atomic.Int64
	nudge    chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// hotKey is a key held in memory.
type hotKey struct {
	key  []byte
	used time.Time
	// touched is when it last reached the keyring.
	touched time.Time
	// held is how long it stays past its time, while the keyring's raft is down.
	held time.Time
}

// Secrets is owner's secrets in store, their keys in the keyring c reaches. It
// starts looking for keys to rotate, at once and then every rotation interval, and
// keys to forget; closing them stops it, and closes c.
func (c *Client) Secrets(store Store, owner string, opts ...SecretsOption) (*Secrets, error) {
	if owner == "" || strings.Contains(owner, "/") {
		return nil, fmt.Errorf("%w: owner %q", ErrInvalid, owner)
	}
	o := options{hotFor: defaultHotFor, holdFor: defaultHoldFor, every: defaultEvery, clock: systemClock{}}
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, fmt.Errorf("secrets: %w", err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Secrets{
		owner: owner, store: store, kr: c, clock: o.clock, genesis: o.genesis,
		hotFor: o.hotFor, holdFor: o.holdFor, every: o.every,
		hot: map[string]*hotKey{}, values: map[string]*heldValue{}, transient: map[string]*keyringv1.StoredKey{}, unreleased: map[string]*keyringv1.StoredKey{},
		nudge: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
	}
	s.wg.Add(2)
	go s.forgetting()
	go s.rotating()
	return s, nil
}

// Close stops the background work, forgets every hot key, and closes the keyring's
// client.
func (s *Secrets) Close() error {
	s.cancel()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, h := range s.hot {
		clear(h.key)
		delete(s.hot, name)
	}
	for name, v := range s.values {
		clear(v.value)
		delete(s.values, name)
	}
	return s.kr.Close()
}

// heldValue is a secret held in memory: its value, the sealed record it was opened
// from, and when it was last read.
type heldValue struct {
	sealed, value []byte
	used          time.Time
}

// heldAs is name's value when the record the store keeps now is the one it was
// opened from: a change made anywhere since is never answered from memory.
func (s *Secrets) heldAs(name string, sealed []byte) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[name]
	if !ok || !bytes.Equal(v.sealed, sealed) {
		return nil, false
	}
	v.used = s.clock.Now()
	return bytes.Clone(v.value), true
}

func (s *Secrets) hold(name string, sealed, value []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.values[name]; ok {
		clear(old.value)
	}
	s.values[name] = &heldValue{sealed: bytes.Clone(sealed), value: bytes.Clone(value), used: s.clock.Now()}
}

func (s *Secrets) release(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.values[name]; ok {
		clear(v.value)
		delete(s.values, name)
	}
}

func (s *Secrets) ref(key string) (*keyringv1.KeyRef, error) {
	name, err := keyName(key)
	if err != nil {
		return nil, err
	}
	return &keyringv1.KeyRef{Owner: s.owner, Name: name}, nil
}

func keyOfRef(ref *keyringv1.KeyRef) string { return strings.Join(ref.GetName(), "/") }

// hotVersion is the prefix every copy of one version of a key is held under.
func hotVersion(key string, version uint64) string {
	return key + "#" + strconv.FormatUint(version, 10) + "/"
}

// genesisKey is whether a key is one encrypted to the genesis ring: the keyring
// numbers the versions it stores from 1, and stores none in that ring.
func genesisKey(version uint64) bool { return version == 0 }

// hotNameOf is the name a key in use is held under: its version and copy, as two
// copies of one version are two keys, or for a genesis key, which has none, the key
// itself.
func hotNameOf(sk *keyringv1.StoredKey) string {
	if genesisKey(sk.GetVersion()) {
		sum := sha256.Sum256(sk.GetR())
		return keyOfRef(sk.GetRef()) + "#" + sk.GetRing() + ":" + hex.EncodeToString(sum[:8])
	}
	return hotVersion(keyOfRef(sk.GetRef()), sk.GetVersion()) + sk.GetCopy()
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
	if err := s.store.Put(ctx, name, sealed); err != nil {
		return err
	}
	s.hold(name, sealed, value)
	if genesisKey(sk.GetVersion()) {
		s.rotateSoon()
	}
	return nil
}

// Get is a secret's value: from memory while the store keeps the record it was
// opened from, else opened with the key and version it was sealed under. Every
// value handed out is the caller's own copy.
func (s *Secrets) Get(ctx context.Context, name string) ([]byte, error) {
	if name == "" {
		return nil, ErrInvalid
	}
	raw, err := s.store.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	if v, ok := s.heldAs(name, raw); ok {
		return v, nil
	}
	v, err := s.open(ctx, name, raw)
	if err != nil {
		return nil, err
	}
	s.hold(name, raw, v)
	return v, nil
}

// Delete removes a secret.
func (s *Secrets) Delete(ctx context.Context, name string) error {
	if name == "" {
		return ErrInvalid
	}
	s.release(name)
	return s.store.Delete(ctx, name)
}

// List is the names of the secrets starting with prefix.
func (s *Secrets) List(ctx context.Context, prefix string) ([]string, error) {
	return s.store.List(ctx, prefix)
}

// valueAAD binds a sealed secret to its owner and name, and to the key, version,
// copy and ring it was sealed under, so it opens nowhere else.
func valueAAD(owner, name string, sk *keyringv1.StoredKey) []byte {
	return []byte("tau/secrets/value/v3\x00" + owner + "\x00" + name + "\x00" + keyOfRef(sk.GetRef()) + "\x00" + strconv.FormatUint(sk.GetVersion(), 10) + "\x00" + sk.GetCopy() + "\x00" + sk.GetRing())
}

func (s *Secrets) seal(name string, sk *keyringv1.StoredKey, sym, value []byte) ([]byte, error) {
	nonce, ciphertext, err := seal(sym, value, valueAAD(s.owner, name, sk))
	if err != nil {
		return nil, err
	}
	sealed := &keyringv1.Sealed{Key: sk.GetRef(), Version: sk.GetVersion(), Copy: sk.GetCopy(), Ring: sk.GetRing(), Nonce: nonce, Ciphertext: ciphertext}
	if genesisKey(sk.GetVersion()) {
		sealed.GenesisR, sealed.GenesisKey = sk.GetR(), sk.GetEncrypted()
	}
	return sealed.MarshalVT()
}

// sealed reads a secret's sealed bytes, refusing one sealed under another owner's key.
func (s *Secrets) sealed(raw []byte) (*keyringv1.Sealed, error) {
	sealed := new(keyringv1.Sealed)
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
	sk := &keyringv1.StoredKey{Ref: sealed.GetKey(), Version: sealed.GetVersion(), Copy: sealed.GetCopy(), Ring: sealed.GetRing(), R: sealed.GetGenesisR(), Encrypted: sealed.GetGenesisKey()}
	var sym []byte
	if genesisKey(sealed.GetVersion()) {
		sym, err = s.keyOf(ctx, sk)
	} else {
		sym, err = s.keyAt(ctx, sk)
	}
	if err != nil {
		return nil, err
	}
	defer clear(sym)
	return unseal(sym, sealed.GetNonce(), sealed.GetCiphertext(), valueAAD(s.owner, name, sk))
}

// current is a key's newest version, asked of the keyring on every write so a
// writer takes up a rotation as soon as it lands; made and stored when there is none.
// A keyring that cannot answer is the genesis ring's turn, when this service falls
// back to it.
func (s *Secrets) current(ctx context.Context, ref *keyringv1.KeyRef) (*keyringv1.StoredKey, []byte, error) {
	sk, err := s.kr.key(ctx, ref, 0, "")
	switch {
	case errors.Is(err, errNoKey):
		return s.mint(ctx, ref)
	case err != nil && s.genesis:
		return s.onGenesis(ctx, ref, err)
	case err != nil:
		return nil, nil, err
	}
	s.mu.Lock()
	delete(s.transient, keyOfRef(ref))
	s.mu.Unlock()
	sym, err := s.keyOf(ctx, sk)
	return sk, sym, err
}

// onGenesis is a key's genesis key: the one in use while the keyring cannot keep
// one, or a new one, encrypted to the genesis ring. Every secret sealed under it
// carries it, encrypted, since the keyring stores none in that ring. why is what
// the keyring answered instead of keeping a key.
func (s *Secrets) onGenesis(ctx context.Context, ref *keyringv1.KeyRef, why error) (*keyringv1.StoredKey, []byte, error) {
	k := keyOfRef(ref)
	s.mu.Lock()
	sk, ok := s.transient[k]
	s.mu.Unlock()
	if ok {
		if sym, held := s.hotKey(ctx, sk); held {
			return sk, sym, nil
		}
	}
	sym, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	sk, err = s.kr.wrapGenesis(ctx, ref, sym)
	if err != nil {
		clear(sym)
		return nil, nil, errors.Join(why, err)
	}
	sk.StoredAt = s.clock.Now().UnixNano()
	logger.Warnf("%s: key %s sealed under the genesis ring: %s", s.owner, keyOfRef(ref), why)
	s.keep(sk, sym)
	s.mu.Lock()
	s.transient[k] = sk
	s.mu.Unlock()
	return sk, bytes.Clone(sym), nil
}

// mint makes a new version of a key and stores it in the best ring on offer. A
// version another node stored moments before is the one kept, and used here too.
//
// Every key handed out is the caller's own copy, cleared by the caller: the one in
// memory is cleared when it is forgotten, never under a caller still using it.
func (s *Secrets) mint(ctx context.Context, ref *keyringv1.KeyRef) (*keyringv1.StoredKey, []byte, error) {
	sym, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	sk, kept, err := s.kr.store(ctx, ref, sym)
	if err != nil {
		clear(sym)
		if s.genesis {
			return s.onGenesis(ctx, ref, err)
		}
		return nil, nil, err
	}
	if subtle.ConstantTimeCompare(sym, kept) != 1 {
		clear(sym)
	}
	s.keep(sk, kept)
	return sk, bytes.Clone(kept), nil
}

// real is a new version of a key in a ring of the keyring, never on genesis: what a
// rotation moves transient secrets to.
func (s *Secrets) real(ctx context.Context, ref *keyringv1.KeyRef) (*keyringv1.StoredKey, []byte, error) {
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
	s.keep(sk, kept)
	return sk, bytes.Clone(kept), nil
}

// keyAt is the stored copy of a key that named names: hot, or opened from its ring.
func (s *Secrets) keyAt(ctx context.Context, named *keyringv1.StoredKey) ([]byte, error) {
	if sym, ok := s.hotKey(ctx, named); ok {
		return sym, nil
	}
	sk, err := s.kr.key(ctx, named.GetRef(), named.GetVersion(), named.GetCopy())
	if err != nil {
		return nil, err
	}
	return s.keyOf(ctx, sk)
}

func (s *Secrets) keyOf(ctx context.Context, sk *keyringv1.StoredKey) ([]byte, error) {
	if sym, ok := s.hotKey(ctx, sk); ok {
		return sym, nil
	}
	open := s.kr.open
	if genesisKey(sk.GetVersion()) {
		open = s.kr.openGenesis
	}
	sym, err := open(ctx, sk)
	if err != nil {
		return nil, err
	}
	s.keep(sk, sym)
	return bytes.Clone(sym), nil
}

// hotKey is sk's key from memory, when it is held. A key that last reached the
// keyring hotFor or more ago reaches it again, once, so the keyring sees its copy
// used: a copy released elsewhere that this node still uses then keeps.
func (s *Secrets) hotKey(ctx context.Context, sk *keyringv1.StoredKey) ([]byte, bool) {
	sym, stale, ok := s.held(sk)
	if ok && stale {
		if err := s.kr.touch(ctx, sk); err != nil {
			logger.Warnf("%s: telling the keyring key %s version %d copy %s is in use: %s", s.owner, keyOfRef(sk.GetRef()), sk.GetVersion(), sk.GetCopy(), err)
		}
	}
	return sym, ok
}

// held is sk's key from memory, and whether it is time it reached the keyring,
// which it is then taken to have.
func (s *Secrets) held(sk *keyringv1.StoredKey) (sym []byte, stale, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hot[hotNameOf(sk)]
	if !ok {
		return nil, false, false
	}
	now := s.clock.Now()
	h.used = now
	if !genesisKey(sk.GetVersion()) && now.Sub(h.touched) >= s.hotFor {
		h.touched, stale = now, true
	}
	return bytes.Clone(h.key), stale, true
}

// keep holds sym in memory as sk's key, which has just reached the keyring.
func (s *Secrets) keep(sk *keyringv1.StoredKey, sym []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now()
	s.hot[hotNameOf(sk)] = &hotKey{key: sym, used: now, touched: now}
}

// forget drops sk's key from memory.
func (s *Secrets) forget(sk *keyringv1.StoredKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h, ok := s.hot[hotNameOf(sk)]; ok {
		clear(h.key)
		delete(s.hot, hotNameOf(sk))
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
	// A value is opened again from the store with its key when next read; one idle
	// past its time goes.
	for name, v := range s.values {
		if now.Sub(v.used) >= s.hotFor {
			clear(v.value)
			delete(s.values, name)
		}
	}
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

// rotating runs a rotation pass at once, then every rotation interval, or every
// holdFor while secrets are left on the genesis ring, and whenever one is asked for.
func (s *Secrets) rotating() {
	defer s.wg.Done()
	for {
		if err := s.Rotate(s.ctx); err != nil && s.ctx.Err() == nil {
			logger.Errorf("%s: rotating: %s", s.owner, err)
		}
		wait := s.every
		if s.Transient() > 0 {
			wait = min(wait, s.holdFor)
		}
		next := time.NewTimer(wait)
		select {
		case <-s.ctx.Done():
			next.Stop()
			return
		case <-next.C:
		case <-s.nudge:
			next.Stop()
		}
	}
}

// rotateSoon asks for a rotation pass now, without blocking if one is owed already.
func (s *Secrets) rotateSoon() {
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

// sealedSecret is one secret as it is kept: its name, its bytes, and what they say
// it is sealed under.
type sealedSecret struct {
	name   string
	raw    []byte
	sealed *keyringv1.Sealed
}

// Rotate moves every key the service's secrets are sealed under that is due -- the
// best ring on offer is newer than its newest version's, or less than a quarter of
// the newest version's lifetime is left -- to a new version in that ring,
// re-encrypts the secrets sealed under an older version or another copy, and
// releases each copy it moved them all off. The keyring deletes a released copy
// once its lease passes with no use. A rotation another node of the service just
// made is the one taken up. Secrets sealed under the genesis ring move to a ring of
// the keyring whenever it can keep a key. Transient is counted afresh after every
// pass.
func (s *Secrets) Rotate(ctx context.Context) error {
	s.rotation.Lock()
	defer s.rotation.Unlock()
	defer s.recount(ctx)
	all, err := s.secrets(ctx)
	if err != nil {
		return err
	}
	byKey := map[string][]sealedSecret{}
	refs := map[string]*keyringv1.KeyRef{}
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
// VERSION. The keyring keeps a bounded number of versions and releases the oldest
// past it; rotating on regardless, while one secret's re-encryption keeps being
// refused, would put the version it is sealed under on a lease. Finishing first
// keeps at most two versions in use.
func (s *Secrets) rotate(ctx context.Context, ref *keyringv1.KeyRef, secs []sealedSecret) error {
	var sk *keyringv1.StoredKey
	var sym []byte
	sk, err := s.kr.key(ctx, ref, 0, "")
	switch {
	case errors.Is(err, errNoKey):
		// Sealed under genesis only, or under copies the keyring no longer offers as
		// the newest, near their expiry: a new version to move them to.
		if sk, sym, err = s.real(ctx, ref); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		due, err := s.due(ctx, sk)
		if err != nil {
			return err
		}
		// The newest version is opened only to reseal what is still under an older
		// one: a pass with nothing to move costs no partial decryption.
		pending := slices.ContainsFunc(secs, func(sec sealedSecret) bool { return moving(sec, sk) })
		switch {
		case pending:
			if sym, err = s.keyOf(ctx, sk); err != nil {
				return err
			}
		case due:
			if sk, sym, err = s.real(ctx, ref); err != nil {
				return err
			}
		}
	}
	defer clear(sym)
	left := map[string]*keyringv1.StoredKey{}
	kept := map[string]bool{}
	var failures []error
	for _, sec := range secs {
		under := &keyringv1.StoredKey{Ref: sec.sealed.GetKey(), Version: sec.sealed.GetVersion(), Copy: sec.sealed.GetCopy(), Ring: sec.sealed.GetRing()}
		if !moving(sec, sk) {
			kept[hotNameOf(under)] = true
			continue
		}
		moved, err := s.reseal(ctx, sec, sk, sym)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", sec.name, err))
		}
		switch {
		case genesisKey(under.GetVersion()):
		case moved:
			left[hotNameOf(under)] = under
		case err != nil:
			kept[hotNameOf(under)] = true
		default:
			// Changed meanwhile, by a write or another node's rotation: what it is
			// sealed under now is what it keeps.
			if err := s.sealedNow(ctx, sec.name, under, left, kept); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", sec.name, err))
			}
		}
	}
	return errors.Join(append(failures, s.releaseLeft(ctx, ref, left, kept))...)
}

// sealedNow reads again a secret a rotation found changed, which was sealed under
// under: what it is sealed under now is kept, and under is left when that is
// another copy, or the secret is gone. A store that cannot answer keeps under.
func (s *Secrets) sealedNow(ctx context.Context, name string, under *keyringv1.StoredKey, left map[string]*keyringv1.StoredKey, kept map[string]bool) error {
	raw, err := s.store.Get(ctx, name)
	if errors.Is(err, ErrNotFound) {
		left[hotNameOf(under)] = under
		return nil
	}
	if err != nil {
		kept[hotNameOf(under)] = true
		return err
	}
	sealed, err := s.sealed(raw)
	if err != nil {
		kept[hotNameOf(under)] = true
		return err
	}
	now := &keyringv1.StoredKey{Ref: sealed.GetKey(), Version: sealed.GetVersion(), Copy: sealed.GetCopy(), Ring: sealed.GetRing()}
	if hotNameOf(now) == hotNameOf(under) {
		kept[hotNameOf(under)] = true
		return nil
	}
	left[hotNameOf(under)] = under
	if !genesisKey(now.GetVersion()) {
		kept[hotNameOf(now)] = true
	}
	return nil
}

// releaseLeft releases every copy of ref this node moved secrets off, in this pass
// or an earlier one, that no secret this pass read is still sealed under. A copy
// stays to release while a secret is still under it, and while the keyring does not
// answer. A copy this client never saw a secret leave is never released by it. One
// it did see secrets leave may still hold a secret it cannot see, another side's
// after a split: the lease protects that secret, which its own side's use keeps.
// The keyring deletes a copy nobody released when it expires.
func (s *Secrets) releaseLeft(ctx context.Context, ref *keyringv1.KeyRef, left map[string]*keyringv1.StoredKey, kept map[string]bool) error {
	s.mu.Lock()
	maps.Copy(s.unreleased, left)
	pending := map[string]*keyringv1.StoredKey{}
	for name, sk := range s.unreleased {
		if keyOfRef(sk.GetRef()) == keyOfRef(ref) && !kept[name] {
			pending[name] = sk
		}
	}
	s.mu.Unlock()
	var failures []error
	for name, sk := range pending {
		err := s.kr.release(ctx, sk)
		if code := connect.CodeOf(err); err != nil && code != connect.CodeNotFound && code != connect.CodeInvalidArgument {
			failures = append(failures, fmt.Errorf("releasing version %d copy %s: %w", sk.GetVersion(), sk.GetCopy(), err))
			continue
		}
		s.forget(sk)
		s.mu.Lock()
		delete(s.unreleased, name)
		s.mu.Unlock()
	}
	return errors.Join(failures...)
}

// moving is whether a secret is to move to sk: sealed under an older version, under
// another copy of sk's version, which groups formed apart leave once they merge, or
// under the genesis ring.
func moving(sec sealedSecret, sk *keyringv1.StoredKey) bool {
	v := sec.sealed.GetVersion()
	return genesisKey(v) || v < sk.GetVersion() || (v == sk.GetVersion() && sec.sealed.GetCopy() != sk.GetCopy())
}

// Transient is how many of the service's secrets the last rotation pass left sealed
// under the genesis ring rather than a ring of the keyring: none, once the keyring
// can keep a key again. A metric to alarm on: a keyring without a leader stops no
// service, so this is how anyone learns the cloud's own secrets are on genesis.
func (s *Secrets) Transient() int { return int(s.counted.Load()) }

// recount sets Transient from the store as it is now. A store that cannot be read
// at all leaves the last count, the pass having reported why.
func (s *Secrets) recount(ctx context.Context) {
	all, err := s.secrets(ctx)
	if err != nil && len(all) == 0 {
		return
	}
	n := 0
	for _, sec := range all {
		if genesisKey(sec.sealed.GetVersion()) {
			n++
		}
	}
	s.counted.Store(int64(n))
}

// due is whether sk is ageing, or the best ring on offer is newer than the one sk
// is encrypted to.
func (s *Secrets) due(ctx context.Context, sk *keyringv1.StoredKey) (bool, error) {
	if s.ageing(sk) {
		return true, nil
	}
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
func (s *Secrets) reseal(ctx context.Context, sec sealedSecret, sk *keyringv1.StoredKey, sym []byte) (moved bool, err error) {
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
	s.hold(sec.name, again, value)
	return true, nil
}

// ageing is whether less than a quarter of sk's lifetime is left. Rotated then,
// its secrets have a quarter of a lifetime of passes to move before the keyring
// deletes the copy, and a key is rotated for its age once in three quarters of one.
func (s *Secrets) ageing(sk *keyringv1.StoredKey) bool {
	life := sk.GetExpiresAt() - sk.GetStoredAt()
	return life > 0 && s.clock.Now().UnixNano() >= sk.GetExpiresAt()-life/4
}
