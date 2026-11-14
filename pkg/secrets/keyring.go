package secrets

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"

	keyringv2 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2/keyringv2connect"
	"github.com/taubyte/tau/pkg/secrets/tdh"
)

var (
	// ErrNoKeyring is a client that finds no keyring node to ask.
	ErrNoKeyring = errors.New("secrets: no keyring node is reachable")
	// ErrNoRing is a keyring that offers no ring to store a key in.
	ErrNoRing = errors.New("secrets: the keyring offers no ring")
	// ErrNoGenesis is a keyring that offers no genesis ring: no node it reaches
	// took a genesis.yaml.
	ErrNoGenesis = errors.New("secrets: the keyring offers no genesis ring")
	// errNoKey is a key the keyring holds no version of.
	errNoKey = errors.New("secrets: the keyring holds no such key")
)

// keyringClient is the keyring as Secrets uses it, over the nodes it reaches.
type keyringClient struct {
	nodes Nodes

	mu    sync.Mutex
	rings map[string]*keyringv2.Ring
}

func newKeyringClient(nodes Nodes) *keyringClient {
	return &keyringClient{nodes: nodes, rings: map[string]*keyringv2.Ring{}}
}

// first calls fn on the keyring's nodes in turn until one answers. An answer about
// the request -- not found, invalid -- is the answer: another node would give it too.
func (k *keyringClient) first(fn func(api keyringv2connect.KeyringServiceClient) error) error {
	known := k.nodes.Known()
	if len(known) == 0 {
		return ErrNoKeyring
	}
	var failures []error
	for _, id := range known {
		api, err := k.nodes.At(id)
		if err == nil {
			err = fn(api)
		}
		if err == nil {
			return nil
		}
		if code := connect.CodeOf(err); code == connect.CodeNotFound || code == connect.CodeInvalidArgument {
			return err
		}
		failures = append(failures, fmt.Errorf("%s: %w", id, err))
	}
	return fmt.Errorf("%w: %w", ErrNoKeyring, errors.Join(failures...))
}

// offered is the rings the first node that holds any offers, newest first.
func (k *keyringClient) offered(ctx context.Context) ([]*keyringv2.Ring, error) {
	var rings []*keyringv2.Ring
	err := k.first(func(api keyringv2connect.KeyringServiceClient) error {
		res, err := api.Rings(ctx, connect.NewRequest(&keyringv2.Empty{}))
		if err != nil {
			return err
		}
		if len(res.Msg.GetRings()) == 0 {
			return ErrNoRing
		}
		rings = res.Msg.GetRings()
		return nil
	})
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	for _, r := range rings {
		k.rings[r.GetId()] = r
	}
	k.mu.Unlock()
	return rings, nil
}

// ring is one ring's public half, members and threshold, asked of the nodes until
// one holds it. A ring never changes, so what was read once is kept.
func (k *keyringClient) ring(ctx context.Context, id string) (*keyringv2.Ring, error) {
	k.mu.Lock()
	r, ok := k.rings[id]
	k.mu.Unlock()
	if ok {
		return r, nil
	}
	for _, node := range k.nodes.Known() {
		api, err := k.nodes.At(node)
		if err != nil {
			continue
		}
		res, err := api.Rings(ctx, connect.NewRequest(&keyringv2.Empty{}))
		if err != nil {
			continue
		}
		k.mu.Lock()
		for _, r := range res.Msg.GetRings() {
			k.rings[r.GetId()] = r
		}
		r, ok = k.rings[id]
		k.mu.Unlock()
		if ok {
			return r, nil
		}
	}
	return nil, fmt.Errorf("ring %s: %w", id, ErrNoKeyring)
}

// keyAAD binds a key encrypted to a ring to the key it is and the ring it is for.
func keyAAD(ref *keyringv2.KeyRef, ring string) []byte {
	return []byte("tau/secrets/key/v2\x00" + ref.GetOwner() + "\x00" + strings.Join(ref.GetName(), "/") + "\x00" + ring)
}

// store stores key, encrypted to the best ring on offer, as ref's next version. When
// the keyring kept a version stored moments before instead, that version is what
// the caller uses, opened here.
func (k *keyringClient) store(ctx context.Context, ref *keyringv2.KeyRef, key []byte) (*keyringv2.StoredKey, []byte, error) {
	rings, err := k.offered(ctx)
	if err != nil {
		return nil, nil, err
	}
	ring := best(rings)
	if ring == nil {
		return nil, nil, ErrNoRing
	}
	public := tdh.Group.NewElement()
	if err := public.UnmarshalBinary(ring.GetPublic()); err != nil {
		return nil, nil, fmt.Errorf("ring %s's public half: %w", ring.GetId(), err)
	}
	w, err := tdh.Wrap(public, key, keyAAD(ref, ring.GetId()))
	if err != nil {
		return nil, nil, err
	}
	var stored *keyringv2.Stored
	err = k.first(func(api keyringv2connect.KeyringServiceClient) error {
		res, err := api.Store(ctx, connect.NewRequest(&keyringv2.StoreRequest{Ref: ref, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK}))
		if err == nil {
			stored = res.Msg
		}
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if stored.GetStored() {
		return stored.GetNewest(), key, nil
	}
	theirs, err := k.open(ctx, stored.GetNewest())
	if err != nil {
		return nil, nil, err
	}
	return stored.GetNewest(), theirs, nil
}

// key is one version of ref, its newest when v is 0; errNoKey when there is none.
func (k *keyringClient) key(ctx context.Context, ref *keyringv2.KeyRef, v uint64) (*keyringv2.StoredKey, error) {
	var out *keyringv2.StoredKey
	err := k.first(func(api keyringv2connect.KeyringServiceClient) error {
		res, err := api.Key(ctx, connect.NewRequest(&keyringv2.KeyRequest{Ref: ref, Version: v}))
		if err == nil {
			out = res.Msg
		}
		return err
	})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, errors.Join(errNoKey, err)
	}
	return out, err
}

// open combines a threshold of partial decryptions of a stored key, asked of its
// ring's members, into the key. No member ever sees it.
func (k *keyringClient) open(ctx context.Context, sk *keyringv2.StoredKey) ([]byte, error) {
	ring, err := k.ring(ctx, sk.GetRing())
	if err != nil {
		return nil, err
	}
	public := tdh.Group.NewElement()
	if err := public.UnmarshalBinary(ring.GetPublic()); err != nil {
		return nil, fmt.Errorf("ring %s's public half: %w", ring.GetId(), err)
	}
	partials := make([]*tdh.Partial, 0, ring.GetThreshold())
	var failures []error
	for _, member := range ring.GetMembers() {
		if uint32(len(partials)) == ring.GetThreshold() {
			break
		}
		id, err := peer.Decode(member)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		api, err := k.nodes.At(id)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", member, err))
			continue
		}
		res, err := api.Partial(ctx, connect.NewRequest(&keyringv2.KeyRequest{Ref: sk.GetRef(), Version: sk.GetVersion()}))
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", member, err))
			continue
		}
		partials = append(partials, &tdh.Partial{ID: res.Msg.GetId(), D: res.Msg.GetD()})
	}
	if uint32(len(partials)) < ring.GetThreshold() {
		return nil, fmt.Errorf("collected %d of %d partial decryptions of %s: %w", len(partials), ring.GetThreshold(), sk.GetRing(), errors.Join(failures...))
	}
	return tdh.Unwrap(&tdh.Wrapping{R: sk.GetR(), WrappedDEK: sk.GetEncrypted()}, public, partials, uint(ring.GetThreshold()), keyAAD(sk.GetRef(), sk.GetRing()))
}

// genesisRing is the genesis ring as the keyring offers it.
func (k *keyringClient) genesisRing(ctx context.Context) (*keyringv2.Ring, error) {
	rings, err := k.offered(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rings {
		if r.GetGenesis() {
			return r, nil
		}
	}
	return nil, ErrNoGenesis
}

// wrapGenesis encrypts a key to the genesis ring. Nothing is stored: the key goes
// with every secret sealed under it.
func (k *keyringClient) wrapGenesis(ctx context.Context, ref *keyringv2.KeyRef, key []byte) (*keyringv2.StoredKey, error) {
	ring, err := k.genesisRing(ctx)
	if err != nil {
		return nil, err
	}
	public := tdh.Group.NewElement()
	if err := public.UnmarshalBinary(ring.GetPublic()); err != nil {
		return nil, fmt.Errorf("ring %s's public half: %w", ring.GetId(), err)
	}
	w, err := tdh.Wrap(public, key, keyAAD(ref, ring.GetId()))
	if err != nil {
		return nil, err
	}
	return &keyringv2.StoredKey{Ref: ref, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK}, nil
}

// openGenesis is a key encrypted to the genesis ring, opened with the one partial
// decryption any node holding that ring makes: asked of each node in turn, since a
// node that took no genesis.yaml, or another one, holds none.
func (k *keyringClient) openGenesis(ctx context.Context, sk *keyringv2.StoredKey) ([]byte, error) {
	ring, err := k.ring(ctx, sk.GetRing())
	if err != nil {
		return nil, err
	}
	public := tdh.Group.NewElement()
	if err := public.UnmarshalBinary(ring.GetPublic()); err != nil {
		return nil, fmt.Errorf("ring %s's public half: %w", ring.GetId(), err)
	}
	var failures []error
	for _, id := range k.nodes.Known() {
		api, err := k.nodes.At(id)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", id, err))
			continue
		}
		res, err := api.GenesisPartial(ctx, connect.NewRequest(&keyringv2.GenesisRequest{Ref: sk.GetRef(), Ring: sk.GetRing(), R: sk.GetR()}))
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", id, err))
			continue
		}
		p := &tdh.Partial{ID: res.Msg.GetId(), D: res.Msg.GetD()}
		return tdh.Unwrap(&tdh.Wrapping{R: sk.GetR(), WrappedDEK: sk.GetEncrypted()}, public, []*tdh.Partial{p}, 1, keyAAD(sk.GetRef(), sk.GetRing()))
	}
	return nil, fmt.Errorf("no node opened a key in %s: %w", sk.GetRing(), errors.Join(append(failures, ErrNoKeyring)...))
}

// delete removes one version of ref from the keyring.
func (k *keyringClient) delete(ctx context.Context, ref *keyringv2.KeyRef, v uint64) error {
	return k.first(func(api keyringv2connect.KeyringServiceClient) error {
		_, err := api.Delete(ctx, connect.NewRequest(&keyringv2.KeyRequest{Ref: ref, Version: v}))
		return err
	})
}

// healthTimeout bounds asking whether the keyring is healthy: a node that does not
// answer is an answer.
const healthTimeout = 5 * time.Second

// healthy is whether the keyring's raft group has a leader, as a node it reaches says.
func (k *keyringClient) healthy(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	healthy := false
	err := k.first(func(api keyringv2connect.KeyringServiceClient) error {
		res, err := api.Health(ctx, connect.NewRequest(&keyringv2.Empty{}))
		if err == nil {
			healthy = res.Msg.GetHealthy()
		}
		return err
	})
	return err == nil && healthy
}
