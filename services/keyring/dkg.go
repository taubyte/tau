package keyring

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/cloudflare/circl/secretsharing"
	libp2pCrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

const (
	maxPeers            = 10
	maxRounds           = 8
	defaultRoundTimeout = 60 * time.Second
)

// round is one ring's generation this node takes part in. The leader starts it by
// dealing; a peer joins when the first contribution reaches it. A round is named
// by its epoch and roster, so every peer derives the same one.
type round struct {
	id        string
	epoch     uint64
	peers     []string
	threshold uint
	created   time.Time

	dealer *tdh.Dealer
	deal   sync.Once
	key    *tdh.KeySet
	done   chan struct{}
}

// roundID names a round by its epoch and roster; it is the ring's id.
func roundID(epoch uint64, peers []string) string {
	h := sha256.New()
	h.Write([]byte("tau/keyring/round/v2"))
	binary.Write(h, binary.BigEndian, epoch)
	h.Write([]byte(strings.Join(peers, ",")))
	return hex.EncodeToString(h.Sum(nil))
}

// thresholdFor is a majority of the roster, capped so a ring survives losing one
// peer. It is derived, never taken from a caller: a threshold that arrives over
// the wire is one an attacker can set to 1. At two peers that makes it one,
// the price of a ring two nodes can still open after losing either.
func thresholdFor(peers []string) uint {
	majority := len(peers)/2 + 1
	if survivable := len(peers) - 1; survivable > 0 && majority > survivable {
		return uint(survivable)
	}
	return uint(majority)
}

// generateRing runs a round the leader has recorded as started, waits for it, and
// records the ring in the same write that clears the round. Only the leader calls it.
func (srv *server) generateRing(ctx context.Context, epoch uint64, peers []string) (*keyringv1.StoredRing, error) {
	r, err := srv.joinRound(ctx, roundID(epoch, peers), epoch, peers)
	if err != nil {
		return nil, err
	}
	srv.dealOnce(r)
	if err := srv.await(ctx, r); err != nil {
		return nil, err
	}
	record, err := ringRecord(r)
	if err != nil {
		return nil, err
	}
	data, err := record.MarshalVT()
	if err != nil {
		return nil, err
	}
	if err := srv.storage.Write(Write{Key: ringPrefix + r.id, Value: data}, Write{Key: roundPrefix + r.id, Delete: true}); err != nil {
		return nil, fmt.Errorf("recording ring %s: %w", r.id, err)
	}
	return record, nil
}

// ringRecord is a finished round as the storage keeps it.
func ringRecord(r *round) (*keyringv1.StoredRing, error) {
	public, err := r.key.Public.MarshalBinaryCompress()
	if err != nil {
		return nil, fmt.Errorf("marshaling ring %s's public half: %w", r.id, err)
	}
	verification := make([][]byte, len(r.key.Verification))
	for i, v := range r.key.Verification {
		if verification[i], err = v.MarshalBinaryCompress(); err != nil {
			return nil, fmt.Errorf("marshaling ring %s's verification coefficient %d: %w", r.id, i, err)
		}
	}
	return &keyringv1.StoredRing{
		Id:           r.id,
		Epoch:        r.epoch,
		Public:       public,
		Verification: verification,
		Threshold:    uint32(r.threshold),
		Peers:        r.peers,
	}, nil
}

// await waits for a round to finish, or for ctx, the service or the round timeout.
func (srv *server) await(ctx context.Context, r *round) error {
	timer := time.NewTimer(srv.roundTimeout)
	defer timer.Stop()
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-srv.ctx.Done():
		return srv.ctx.Err()
	case <-timer.C:
		return fmt.Errorf("round %s did not complete within %s", r.id, srv.roundTimeout)
	}
}

// joinRound is this node's round, made the first time it hears of it.
func (srv *server) joinRound(ctx context.Context, id string, epoch uint64, peers []string) (*round, error) {
	if id != roundID(epoch, peers) {
		return nil, fmt.Errorf("round %s does not name its epoch and roster", id)
	}
	if !slices.Contains(peers, srv.self()) {
		return nil, fmt.Errorf("this node is not a peer of round %s", id)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if r, ok := srv.rounds[id]; ok {
		return r, nil
	}
	seed, err := srv.dealerSeed(id)
	if err != nil {
		return nil, err
	}
	threshold := thresholdFor(peers)
	dealer, err := tdh.NewDealer(srv.self(), peers, threshold, seed)
	if err != nil {
		return nil, fmt.Errorf("joining round %s: %w", id, err)
	}
	srv.evictOldestLocked()
	r := &round{id: id, epoch: epoch, peers: peers, threshold: threshold, created: srv.clock.Now(), dealer: dealer, done: make(chan struct{})}
	srv.rounds[id] = r
	// A one-peer roster is complete the moment it is made.
	if err := srv.completeLocked(ctx, r); err != nil {
		return nil, err
	}
	return r, nil
}

// evictOldestLocked keeps the round table bounded. A finished round's share is
// already on disk.
func (srv *server) evictOldestLocked() {
	for len(srv.rounds) >= maxRounds {
		var oldest *round
		for _, r := range srv.rounds {
			if oldest == nil || r.created.Before(oldest.created) {
				oldest = r
			}
		}
		delete(srv.rounds, oldest.id)
	}
}

// dealerSeed derives this node's polynomial for one round from its identity, so
// dealing again deals the same. It never leaves the node.
func (srv *server) dealerSeed(id string) ([]byte, error) {
	priv := srv.host.Peerstore().PrivKey(srv.host.ID())
	if priv == nil {
		return nil, errors.New("the node has no private key to derive a contribution from")
	}
	raw, err := libp2pCrypto.MarshalPrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshaling the node's private key: %w", err)
	}
	seed := sha256.New()
	seed.Write(raw)
	seed.Write([]byte(id))
	return seed.Sum(nil), nil
}

// dealOnce sends this node's contribution to every other peer, once per round, to
// each peer apart, so one that does not answer holds up none of the others.
func (srv *server) dealOnce(r *round) {
	r.deal.Do(func() {
		self := srv.self()
		for _, peerID := range r.peers {
			if peerID == self {
				continue
			}
			srv.background(func() {
				if err := srv.contribute(r, peerID); err != nil {
					logger.Errorf("contributing to %s in round %s: %s", peerID, r.id, err)
				}
			})
		}
	})
}

// contribute sends peerID its contribution, and again while the network refused or
// lost it, until the round's time is up: a peer joins a round only once a first
// contribution reaches it, so one lost would stall the round for all of its time.
func (srv *server) contribute(r *round, peerID string) error {
	to, err := peer.Decode(peerID)
	if err != nil {
		return fmt.Errorf("decoding peer: %w", err)
	}
	share, err := r.dealer.ShareFor(peerID)
	if err != nil {
		return err
	}
	payload, err := contribution(srv.self(), r.dealer.Commitment(), share)
	if err != nil {
		return err
	}
	payload.Round, payload.Epoch, payload.Peers = r.id, r.epoch, r.peers
	api, err := srv.dealerAt(to)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(srv.ctx, srv.roundTimeout)
	defer cancel()
	rpc.Retry{For: srv.roundTimeout}.Do(ctx, func() error {
		call, cancel := context.WithTimeout(ctx, callTimeout)
		defer cancel()
		_, err = api.Contribute(call, connect.NewRequest(payload))
		if sendAgain(err) {
			return err
		}
		return nil
	})
	return err
}

// sendAgain is whether a call failed as the network fails one: it never reached
// the peer, or its stream was reset or refused, so sending it again may land it.
func sendAgain(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable || rpc.Unreached(err)
}

// contribution serializes one dealer's commitment and the share it owes one peer.
func contribution(from string, commitment secretsharing.SecretCommitment, share secretsharing.Share) (*keyringv1.Contribution, error) {
	out := &keyringv1.Contribution{From: from, Commitment: make([][]byte, len(commitment))}
	var err error
	for i, c := range commitment {
		if out.Commitment[i], err = c.MarshalBinaryCompress(); err != nil {
			return nil, fmt.Errorf("marshaling commitment coefficient %d: %w", i, err)
		}
	}
	if out.ShareId, err = share.ID.MarshalBinary(); err != nil {
		return nil, fmt.Errorf("marshaling share id: %w", err)
	}
	if out.ShareValue, err = share.Value.MarshalBinary(); err != nil {
		return nil, fmt.Errorf("marshaling share value: %w", err)
	}
	return out, nil
}

// contributed deserializes what contribution serialized.
func contributed(p *keyringv1.Contribution) (secretsharing.SecretCommitment, secretsharing.Share, error) {
	var share secretsharing.Share
	commitment := make(secretsharing.SecretCommitment, len(p.GetCommitment()))
	for i, b := range p.GetCommitment() {
		e := tdh.Group.NewElement()
		if err := e.UnmarshalBinary(b); err != nil {
			return nil, share, fmt.Errorf("commitment coefficient %d: %w", i, err)
		}
		commitment[i] = e
	}
	share.ID = tdh.Group.NewScalar()
	if err := share.ID.UnmarshalBinary(p.GetShareId()); err != nil {
		return nil, share, fmt.Errorf("share id: %w", err)
	}
	share.Value = tdh.Group.NewScalar()
	if err := share.Value.UnmarshalBinary(p.GetShareValue()); err != nil {
		return nil, share, fmt.Errorf("share value: %w", err)
	}
	return commitment, share, nil
}

// receive accepts one peer's contribution, joining the round when this node had
// not heard of it, and finishes once every contribution is in.
func (srv *server) receive(ctx context.Context, p *keyringv1.Contribution) error {
	commitment, share, err := contributed(p)
	if err != nil {
		return err
	}
	r, err := srv.joinRound(ctx, p.GetRound(), p.GetEpoch(), p.GetPeers())
	if err != nil {
		return err
	}
	// The sender waits on this handler; this node's own contribution goes out
	// behind it.
	srv.background(func() { srv.dealOnce(r) })

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if err := r.dealer.Receive(p.GetFrom(), commitment, share); err != nil {
		return err
	}
	return srv.completeLocked(ctx, r)
}

// completeLocked finishes a round whose contributions are all in: this node's share
// goes to its local storage. The leader records the ring once its own round is done.
func (srv *server) completeLocked(ctx context.Context, r *round) error {
	if r.key != nil || !r.dealer.Complete() {
		return nil
	}
	key, err := r.dealer.Finalize()
	if err != nil {
		return fmt.Errorf("finalizing round %s: %w", r.id, err)
	}
	if err := srv.local.Put(ctx, r.id, key.Share); err != nil {
		return fmt.Errorf("storing this node's share of %s: %w", r.id, err)
	}
	r.key = key
	close(r.done)
	return nil
}

// replay regenerates the contribution this node dealt to `to` in a ring's round, so
// a peer that lost its share can rebuild it. Dealing is deterministic, so it is
// the contribution sent the first time.
//
// `to` is the CALLER's identity from the authenticated connection, never from the
// request: handing one peer's share to anybody who names it would let a caller
// collect a threshold of them and rebuild the ring's private key.
func (srv *server) replay(id, to string) (*keyringv1.Contribution, error) {
	r, err := ring(srv.storage, id)
	if err != nil {
		return nil, err
	}
	self := srv.self()
	switch {
	case !slices.Contains(r.GetPeers(), to):
		return nil, fmt.Errorf("%s is not a peer of ring %s", to, id)
	case !slices.Contains(r.GetPeers(), self):
		return nil, fmt.Errorf("this node is not a peer of ring %s", id)
	case to == self:
		return nil, errors.New("a dealer's own contribution never goes over the wire")
	}
	seed, err := srv.dealerSeed(id)
	if err != nil {
		return nil, err
	}
	dealer, err := tdh.NewDealer(self, r.GetPeers(), uint(r.GetThreshold()), seed)
	if err != nil {
		return nil, fmt.Errorf("regenerating the dealer for %s: %w", id, err)
	}
	share, err := dealer.ShareFor(to)
	if err != nil {
		return nil, err
	}
	return contribution(self, dealer.Commitment(), share)
}

// recoverShare rebuilds this node's share of a ring from what every other peer
// replays. The result is checked against the ring's verification vector, not only
// its public half: a peer can keep its constant term, change a higher
// coefficient and still reproduce the public half, while putting this node's share
// off the polynomial everyone else is on.
func (srv *server) recoverShare(ctx context.Context, r *keyringv1.StoredRing) error {
	self := srv.self()
	if !slices.Contains(r.GetPeers(), self) {
		return fmt.Errorf("this node is not a peer of ring %s", r.GetId())
	}
	seed, err := srv.dealerSeed(r.GetId())
	if err != nil {
		return err
	}
	dealer, err := tdh.NewDealer(self, r.GetPeers(), uint(r.GetThreshold()), seed)
	if err != nil {
		return fmt.Errorf("regenerating the dealer for %s: %w", r.GetId(), err)
	}
	for _, peerID := range r.GetPeers() {
		if peerID == self {
			continue
		}
		commitment, share, err := srv.askReplay(peerID, r.GetId())
		if err != nil {
			return fmt.Errorf("replay from %s: %w", peerID, err)
		}
		if err := dealer.Receive(peerID, commitment, share); err != nil {
			return fmt.Errorf("replay from %s: %w", peerID, err)
		}
	}
	recovered, err := dealer.Finalize()
	if err != nil {
		return fmt.Errorf("rebuilding the share of %s: %w", r.GetId(), err)
	}
	verification, err := verificationOf(r)
	if err != nil {
		return err
	}
	if len(verification) == 0 {
		return fmt.Errorf("ring %s carries no verification vector", r.GetId())
	}
	public, err := recovered.Public.MarshalBinaryCompress()
	if err != nil {
		return err
	}
	if !bytes.Equal(public, r.GetPublic()) {
		return fmt.Errorf("the rebuilt share does not belong to ring %s", r.GetId())
	}
	if !tdh.VerifyShare(verification, recovered.Share) {
		return fmt.Errorf("the rebuilt share of %s does not sit on the ring's polynomial", r.GetId())
	}
	return srv.local.Put(ctx, r.GetId(), recovered.Share)
}

func (srv *server) askReplay(peerID, id string) (secretsharing.SecretCommitment, secretsharing.Share, error) {
	to, err := peer.Decode(peerID)
	if err != nil {
		return nil, secretsharing.Share{}, err
	}
	api, err := srv.dealerAt(to)
	if err != nil {
		return nil, secretsharing.Share{}, err
	}
	ctx, cancel := context.WithTimeout(srv.ctx, callTimeout)
	defer cancel()
	resp, err := api.Replay(ctx, connect.NewRequest(&keyringv1.ReplayRequest{Ring: id}))
	if err != nil {
		return nil, secretsharing.Share{}, err
	}
	return contributed(resp.Msg)
}
