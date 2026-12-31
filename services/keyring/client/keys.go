package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

var (
	// ErrUnreachable is a client that finds no keyring node to ask.
	ErrUnreachable = errors.New("secrets: no keyring node is reachable")
	// ErrNoRing is a keyring that offers no ring to store a key in.
	ErrNoRing = errors.New("secrets: the keyring offers no ring")
	// ErrNoGenesis is a keyring that offers no genesis ring: no node it reaches
	// took a genesis.yaml.
	ErrNoGenesis = errors.New("secrets: the keyring offers no genesis ring")
	// errNoKey is a key the keyring holds no version of.
	errNoKey = errors.New("secrets: the keyring holds no such key")
)

// first calls fn on the keyring's nodes in turn until one answers. An answer about
// the request -- not found, invalid -- is the answer: another node would give it too.
// While it reaches no node, none being found or none it calls reached, it asks again
// as the node's rpc.Retry says a client waits for a service it cannot reach yet. A
// call that reached the keyring is never repeated.
func (c *Client) first(ctx context.Context, fn func(api keyringv1connect.KeyringServiceClient) error) error {
	var err error
	// Do's own error is the last attempt's, which err holds.
	rpc.RetryOf(c.node).Do(ctx, func() error {
		var reached bool
		reached, err = c.once(fn)
		if reached {
			return nil
		}
		return err
	})
	return err
}

// once is one pass of first over the nodes found, and whether it reached any.
func (c *Client) once(fn func(api keyringv1connect.KeyringServiceClient) error) (bool, error) {
	known := c.Known()
	if len(known) == 0 {
		return false, ErrUnreachable
	}
	var (
		failures []error
		reached  bool
	)
	for _, id := range known {
		api, err := c.At(id)
		if err == nil {
			err = fn(api)
		}
		if err == nil {
			return true, nil
		}
		if code := connect.CodeOf(err); code == connect.CodeNotFound || code == connect.CodeInvalidArgument {
			return true, err
		}
		reached = reached || !rpc.Unreached(err)
		failures = append(failures, fmt.Errorf("%s: %w", id, err))
	}
	return reached, unreachable(failures)
}

// unreachable is ErrUnreachable, with why each node asked failed.
func unreachable(failures []error) error {
	if len(failures) == 0 {
		return ErrUnreachable
	}
	return fmt.Errorf("%w: %w", ErrUnreachable, failed(failures))
}

// failed joins why each node asked failed, those to send again first: the call
// answers with the first one's code, and such a node may answer when it is asked
// again, whatever the others said.
func failed(failures []error) error {
	slices.SortStableFunc(failures, func(a, b error) int {
		switch {
		case sendAgain(a) == sendAgain(b):
			return 0
		case sendAgain(a):
			return -1
		default:
			return 1
		}
	})
	return errors.Join(failures...)
}

// sendAgain is whether a call failed with what its caller sends again: it was
// Unavailable, or it never reached the node.
func sendAgain(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable || rpc.Unreached(err)
}

// read is fn, a call that changes nothing, asked again as rpc.Reads says within the
// node's retry.
func (c *Client) read(ctx context.Context, fn func(context.Context) error) error {
	return rpc.RetryOf(c.node).Repeat(ctx, rpc.Reads{}, fn)
}

// offered is the rings the first node that holds any offers, newest first.
func (c *Client) offered(ctx context.Context) ([]*keyringv1.Ring, error) {
	var rings []*keyringv1.Ring
	err := c.read(ctx, func(ctx context.Context) error {
		return c.first(ctx, func(api keyringv1connect.KeyringServiceClient) error {
			res, err := api.Rings(ctx, connect.NewRequest(&keyringv1.Empty{}))
			if err != nil {
				return err
			}
			if len(res.Msg.GetRings()) == 0 {
				return ErrNoRing
			}
			rings = res.Msg.GetRings()
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	c.ringsMu.Lock()
	for _, r := range rings {
		c.rings[r.GetId()] = r
	}
	c.ringsMu.Unlock()
	return rings, nil
}

// ring is one ring's public half, peers and threshold, asked of the nodes until
// one holds it. A ring never changes, so what was read once is kept.
func (c *Client) ring(ctx context.Context, id string) (*keyringv1.Ring, error) {
	c.ringsMu.Lock()
	r, ok := c.rings[id]
	c.ringsMu.Unlock()
	if ok {
		return r, nil
	}
	var failures []error
	for _, node := range c.Known() {
		api, err := c.At(node)
		if err == nil {
			r, err = c.ringAt(ctx, api, id)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", node, err))
			continue
		}
		if r != nil {
			return r, nil
		}
	}
	return nil, fmt.Errorf("ring %s: %w", id, unreachable(failures))
}

// ringAt is ring id as one node offers it, nil when it offers no such ring; every
// ring it offers is kept.
func (c *Client) ringAt(ctx context.Context, api keyringv1connect.KeyringServiceClient, id string) (*keyringv1.Ring, error) {
	res, err := api.Rings(ctx, connect.NewRequest(&keyringv1.Empty{}))
	if err != nil {
		return nil, err
	}
	c.ringsMu.Lock()
	defer c.ringsMu.Unlock()
	for _, r := range res.Msg.GetRings() {
		c.rings[r.GetId()] = r
	}
	return c.rings[id], nil
}

// keyAAD binds a key encrypted to a ring to the key it is and the ring it is for.
func keyAAD(ref *keyringv1.KeyRef, ring string) []byte {
	return []byte("tau/secrets/key/v2\x00" + ref.GetOwner() + "\x00" + strings.Join(ref.GetName(), "/") + "\x00" + ring)
}

// store stores key, encrypted to the best ring on offer, as ref's next version. When
// the keyring kept a version stored moments before instead, that version is what
// the caller uses, opened here.
//
// A ring offered can have been retired on the leader already, by a node that has
// not applied the retirement or by best preferring it to the newest, and the
// leader answers that as not found: the key goes to the best ring any node offers
// of those not refused yet.
func (c *Client) store(ctx context.Context, ref *keyringv1.KeyRef, key []byte) (*keyringv1.StoredKey, []byte, error) {
	refused := map[string]bool{}
	var stored *keyringv1.Stored
	for stored == nil {
		ring, err := c.bestOffered(ctx, refused)
		if err != nil {
			return nil, nil, err
		}
		stored, err = c.storeTo(ctx, ring, ref, key)
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
			refused[ring.GetId()] = true
		case err != nil:
			return nil, nil, err
		}
	}
	if stored.GetStored() {
		return stored.GetNewest(), key, nil
	}
	theirs, err := c.open(ctx, stored.GetNewest())
	if err != nil {
		return nil, nil, err
	}
	return stored.GetNewest(), theirs, nil
}

// bestOffered is the best ring offered that is not refused: the first node's offer,
// or once a ring was refused, any node's.
func (c *Client) bestOffered(ctx context.Context, refused map[string]bool) (*keyringv1.Ring, error) {
	rings, err := c.offered(ctx)
	if err != nil {
		return nil, err
	}
	if r := best(without(rings, refused)); r != nil {
		return r, nil
	}
	if len(refused) == 0 {
		return nil, ErrNoRing
	}
	var failures []error
	for _, node := range c.Known() {
		api, err := c.At(node)
		var res *connect.Response[keyringv1.RingList]
		if err == nil {
			res, err = api.Rings(ctx, connect.NewRequest(&keyringv1.Empty{}))
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", node, err))
			continue
		}
		if r := best(without(res.Msg.GetRings(), refused)); r != nil {
			return r, nil
		}
	}
	if len(failures) > 0 {
		return nil, fmt.Errorf("%w: %w", ErrNoRing, unreachable(failures))
	}
	return nil, ErrNoRing
}

// without is rings less those refused.
func without(rings []*keyringv1.Ring, refused map[string]bool) []*keyringv1.Ring {
	out := make([]*keyringv1.Ring, 0, len(rings))
	for _, r := range rings {
		if !refused[r.GetId()] {
			out = append(out, r)
		}
	}
	return out
}

// storeTo asks the keyring to keep key, encrypted to ring, as ref's next version.
func (c *Client) storeTo(ctx context.Context, ring *keyringv1.Ring, ref *keyringv1.KeyRef, key []byte) (*keyringv1.Stored, error) {
	public := tdh.Group.NewElement()
	if err := public.UnmarshalBinary(ring.GetPublic()); err != nil {
		return nil, fmt.Errorf("ring %s's public half: %w", ring.GetId(), err)
	}
	w, err := tdh.Wrap(public, key, keyAAD(ref, ring.GetId()))
	if err != nil {
		return nil, err
	}
	var stored *keyringv1.Stored
	err = c.first(ctx, func(api keyringv1connect.KeyringServiceClient) error {
		res, err := api.Store(ctx, connect.NewRequest(&keyringv1.StoreRequest{Ref: ref, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK}))
		if err == nil {
			stored = res.Msg
		}
		return err
	})
	return stored, err
}

// key is one stored copy of ref: the copy of version v named, v's newest copy when
// none is, or ref's newest when v is 0; errNoKey when there is none.
func (c *Client) key(ctx context.Context, ref *keyringv1.KeyRef, v uint64, copyID string) (*keyringv1.StoredKey, error) {
	var out *keyringv1.StoredKey
	err := c.read(ctx, func(ctx context.Context) error {
		return c.first(ctx, func(api keyringv1connect.KeyringServiceClient) error {
			res, err := api.Key(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: ref, Version: v, Copy: copyID}))
			if err == nil {
				out = res.Msg
			}
			return err
		})
	})
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, errors.Join(errNoKey, err)
	}
	return out, err
}

// open combines a threshold of partial decryptions of a stored key, asked of its
// ring's peers, into the key. No peer ever sees it. Asking is a read, asked again
// while too few peers answered.
func (c *Client) open(ctx context.Context, sk *keyringv1.StoredKey) ([]byte, error) {
	var key []byte
	err := c.read(ctx, func(ctx context.Context) error {
		var err error
		key, err = c.openOnce(ctx, sk)
		return err
	})
	return key, err
}

func (c *Client) openOnce(ctx context.Context, sk *keyringv1.StoredKey) ([]byte, error) {
	ring, err := c.ring(ctx, sk.GetRing())
	if err != nil {
		return nil, err
	}
	public := tdh.Group.NewElement()
	if err := public.UnmarshalBinary(ring.GetPublic()); err != nil {
		return nil, fmt.Errorf("ring %s's public half: %w", ring.GetId(), err)
	}
	partials := make([]*tdh.Partial, 0, ring.GetThreshold())
	var failures []error
	for _, peerID := range ring.GetPeers() {
		if uint32(len(partials)) == ring.GetThreshold() {
			break
		}
		id, err := peer.Decode(peerID)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		api, err := c.At(id)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", peerID, err))
			continue
		}
		res, err := api.Partial(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: sk.GetRef(), Version: sk.GetVersion(), Copy: sk.GetCopy()}))
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", peerID, err))
			continue
		}
		partials = append(partials, &tdh.Partial{ID: res.Msg.GetId(), D: res.Msg.GetD()})
	}
	if uint32(len(partials)) < ring.GetThreshold() {
		return nil, fmt.Errorf("collected %d of %d partial decryptions of %s: %w", len(partials), ring.GetThreshold(), sk.GetRing(), failed(failures))
	}
	return tdh.Unwrap(&tdh.Wrapping{R: sk.GetR(), WrappedDEK: sk.GetEncrypted()}, public, partials, uint(ring.GetThreshold()), keyAAD(sk.GetRef(), sk.GetRing()))
}

// genesisRing is the genesis ring as the keyring offers it.
func (c *Client) genesisRing(ctx context.Context) (*keyringv1.Ring, error) {
	rings, err := c.offered(ctx)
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
func (c *Client) wrapGenesis(ctx context.Context, ref *keyringv1.KeyRef, key []byte) (*keyringv1.StoredKey, error) {
	ring, err := c.genesisRing(ctx)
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
	return &keyringv1.StoredKey{Ref: ref, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK}, nil
}

// openGenesis is a key encrypted to the genesis ring, opened with the one partial
// decryption any node holding that ring makes: asked of each node in turn, since a
// node that took no genesis.yaml, or another one, holds none. Asking is a read, asked
// again while no node answered.
func (c *Client) openGenesis(ctx context.Context, sk *keyringv1.StoredKey) ([]byte, error) {
	var key []byte
	err := c.read(ctx, func(ctx context.Context) error {
		var err error
		key, err = c.openGenesisOnce(ctx, sk)
		return err
	})
	return key, err
}

func (c *Client) openGenesisOnce(ctx context.Context, sk *keyringv1.StoredKey) ([]byte, error) {
	ring, err := c.ring(ctx, sk.GetRing())
	if err != nil {
		return nil, err
	}
	public := tdh.Group.NewElement()
	if err := public.UnmarshalBinary(ring.GetPublic()); err != nil {
		return nil, fmt.Errorf("ring %s's public half: %w", ring.GetId(), err)
	}
	var failures []error
	for _, id := range c.Known() {
		api, err := c.At(id)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", id, err))
			continue
		}
		res, err := api.GenesisPartial(ctx, connect.NewRequest(&keyringv1.GenesisRequest{Ref: sk.GetRef(), Ring: sk.GetRing(), R: sk.GetR()}))
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", id, err))
			continue
		}
		p := &tdh.Partial{ID: res.Msg.GetId(), D: res.Msg.GetD()}
		return tdh.Unwrap(&tdh.Wrapping{R: sk.GetR(), WrappedDEK: sk.GetEncrypted()}, public, []*tdh.Partial{p}, 1, keyAAD(sk.GetRef(), sk.GetRing()))
	}
	return nil, fmt.Errorf("no node opened a key in %s: %w", sk.GetRing(), unreachable(failures))
}

// release tells the keyring nothing of this client needs the copy sk names any
// more. The keyring decides what to do with it: it keeps it for a lease, for a use
// this client did not see, then deletes it.
func (c *Client) release(ctx context.Context, sk *keyringv1.StoredKey) error {
	return c.first(ctx, func(api keyringv1connect.KeyringServiceClient) error {
		_, err := api.Release(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: sk.GetRef(), Version: sk.GetVersion(), Copy: sk.GetCopy()}))
		return err
	})
}

// touch reads the copy sk names once, for the keyring to see it used, and keeps
// no answer: a key held in memory is used without the keyring otherwise hearing of
// it. Bounded, and never asked again.
func (c *Client) touch(ctx context.Context, sk *keyringv1.StoredKey) error {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	return c.first(ctx, func(api keyringv1connect.KeyringServiceClient) error {
		_, err := api.Key(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: sk.GetRef(), Version: sk.GetVersion(), Copy: sk.GetCopy()}))
		return err
	})
}

// healthTimeout bounds asking whether the keyring is healthy, or touching a key:
// a node that does not answer is an answer.
const healthTimeout = 5 * time.Second

// healthy is whether the keyring's raft group has a leader, as a node it reaches says.
func (c *Client) healthy(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	healthy := false
	err := c.first(ctx, func(api keyringv1connect.KeyringServiceClient) error {
		res, err := api.Health(ctx, connect.NewRequest(&keyringv1.Empty{}))
		if err == nil {
			healthy = res.Msg.GetHealthy()
		}
		return err
	})
	return err == nil && healthy
}
