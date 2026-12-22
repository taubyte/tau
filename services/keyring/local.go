package keyring

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/cloudflare/circl/secretsharing"
	"github.com/ipfs/go-datastore"
	libp2pCrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/p2p/helpers"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// Local is where a node keeps its shares of the rings it is in: on this node
// only, never in the keyring's storage.
type Local interface {
	Put(ctx context.Context, ring string, share secretsharing.Share) error
	Get(ctx context.Context, ring string) (secretsharing.Share, error)
	// StoredAt is when this node stored its share of ring, on its own clock.
	StoredAt(ctx context.Context, ring string) (time.Time, error)
	Delete(ctx context.Context, ring string) error
	Close() error
}

// Clock is where the keyring reads the time.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

const sharePrefix = "/shares/"

// shares is Local in a datastore under the node's directory, each share sealed
// before it reaches the disk.
type shares struct {
	ds     datastore.Batching
	atRest *atRest
	clock  Clock
}

func openShares(root string, atRest *atRest, clock Clock) (*shares, error) {
	ds, err := helpers.NewDatastore(path.Join(root, "shares"))
	if err != nil {
		return nil, fmt.Errorf("keyring: opening the share store: %w", err)
	}
	return &shares{ds: ds, atRest: atRest, clock: clock}, nil
}

func (s *shares) Put(ctx context.Context, ring string, share secretsharing.Share) error {
	id, err := share.ID.MarshalBinary()
	if err != nil {
		return fmt.Errorf("marshaling share id: %w", err)
	}
	value, err := share.Value.MarshalBinary()
	if err != nil {
		return fmt.Errorf("marshaling share value: %w", err)
	}
	m := keyringv1.StoredShare{Id: id, Value: value, StoredAt: s.clock.Now().UnixNano()}
	data, err := m.MarshalVT()
	if err != nil {
		return fmt.Errorf("marshaling share: %w", err)
	}
	if data, err = s.atRest.seal(data); err != nil {
		return err
	}
	key := datastore.NewKey(sharePrefix + ring)
	if err := s.ds.Put(ctx, key, data); err != nil {
		return fmt.Errorf("storing share of %s: %w", ring, err)
	}
	// A share that is not durable is a ring this node can no longer answer for.
	return s.ds.Sync(ctx, key)
}

func (s *shares) stored(ctx context.Context, ring string) (*keyringv1.StoredShare, error) {
	sealed, err := s.ds.Get(ctx, datastore.NewKey(sharePrefix+ring))
	if err != nil {
		return nil, fmt.Errorf("share of %s: %w", ring, err)
	}
	data, err := s.atRest.open(sealed)
	if err != nil {
		return nil, fmt.Errorf("share of %s: %w", ring, err)
	}
	stored := new(keyringv1.StoredShare)
	if err := codec.DecodeNonEmpty(data, stored); err != nil {
		return nil, fmt.Errorf("share of %s: %w", ring, err)
	}
	return stored, nil
}

func (s *shares) Get(ctx context.Context, ring string) (secretsharing.Share, error) {
	var share secretsharing.Share
	stored, err := s.stored(ctx, ring)
	if err != nil {
		return share, err
	}
	share.ID = tdh.Group.NewScalar()
	if err := share.ID.UnmarshalBinary(stored.GetId()); err != nil {
		return share, fmt.Errorf("share of %s's id: %w", ring, err)
	}
	share.Value = tdh.Group.NewScalar()
	if err := share.Value.UnmarshalBinary(stored.GetValue()); err != nil {
		return share, fmt.Errorf("share of %s's value: %w", ring, err)
	}
	return share, nil
}

func (s *shares) StoredAt(ctx context.Context, ring string) (time.Time, error) {
	stored, err := s.stored(ctx, ring)
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, stored.GetStoredAt()), nil
}

func (s *shares) Delete(ctx context.Context, ring string) error {
	if err := s.ds.Delete(ctx, datastore.NewKey(sharePrefix+ring)); err != nil {
		return fmt.Errorf("deleting share of %s: %w", ring, err)
	}
	return nil
}

func (s *shares) Close() error { return s.ds.Close() }

const (
	atRestInfo = "tau/keyring/share-at-rest/v2"
	// AtRestKeySize is the length of a generated at-rest key, in bytes.
	AtRestKeySize = 32
)

// GenerateAtRestKey makes a key an operator can configure as Config.Key.
func GenerateAtRestKey() (string, error) {
	key := make([]byte, AtRestKeySize)
	if _, err := rand.Read(key); err != nil {
		return "", fmt.Errorf("generating an at-rest key: %w", err)
	}
	return base64.StdEncoding.EncodeToString(key), nil
}

// atRest seals this node's shares before they touch the disk. A share is the one
// piece of key material a node cannot re-derive, so the key sealing it comes from
// the configuration when there is one, which the disk does not hold; otherwise
// from the node's identity, which keeps an unconfigured cloud working.
type atRest struct {
	aead       cipher.AEAD
	configured bool
}

func newAtRest(node host.Host, configured string) (*atRest, error) {
	material := []byte(configured)
	if configured == "" {
		priv := node.Peerstore().PrivKey(node.ID())
		if priv == nil {
			return nil, errors.New("keyring: the node has no private key to seal its shares with")
		}
		raw, err := libp2pCrypto.MarshalPrivateKey(priv)
		if err != nil {
			return nil, fmt.Errorf("keyring: marshaling the node's private key: %w", err)
		}
		material = raw
	}
	key, err := hkdf.Key(sha256.New, material, []byte(node.ID().String()), atRestInfo, 32)
	if err != nil {
		return nil, fmt.Errorf("keyring: deriving the share-sealing key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &atRest{aead: aead, configured: configured != ""}, nil
}

// posture describes what protects the shares, for the operator to see.
func (a *atRest) posture() string {
	if a.configured {
		return "keyring: shares are sealed with the configured at-rest key"
	}
	return "keyring: shares are sealed with node-local material only: no at-rest key is configured, so this node's data directory is enough to read its shares"
}

func (a *atRest) seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, a.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("share nonce: %w", err)
	}
	return a.aead.Seal(nonce, nonce, plaintext, nil), nil
}

func (a *atRest) open(sealed []byte) ([]byte, error) {
	if len(sealed) < a.aead.NonceSize() {
		return nil, errors.New("a stored share is too short")
	}
	nonce, body := sealed[:a.aead.NonceSize()], sealed[a.aead.NonceSize():]
	plaintext, err := a.aead.Open(nil, nonce, body, nil)
	if err != nil {
		return nil, fmt.Errorf("opening a stored share: %w", err)
	}
	return plaintext, nil
}
