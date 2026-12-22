package keyring

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/cloudflare/circl/group"
	"github.com/cloudflare/circl/secretsharing"
	"github.com/ipfs/go-datastore"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/genesis"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// genesisShare is the name a node keeps its share of the genesis ring under in
// Local: the whole of the ring's private half, from the genesis.yaml it took.
const genesisShare = "genesis"

// ErrNotGenesis is a genesis key that does not decode.
var ErrNotGenesis = errors.New("keyring: not a genesis key")

// GenerateGenesis makes a genesis key, as genesis.yaml carries it.
func GenerateGenesis() (string, error) {
	raw, err := tdh.Group.RandomNonZeroScalar(rand.Reader).MarshalBinary()
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// parseGenesis is a genesis key as the one share of the genesis ring.
func parseGenesis(encoded string) (secretsharing.Share, error) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return secretsharing.Share{}, fmt.Errorf("%w: %w", ErrNotGenesis, err)
	}
	x := tdh.Group.NewScalar()
	if err := x.UnmarshalBinary(raw); err != nil || x.IsZero() {
		return secretsharing.Share{}, ErrNotGenesis
	}
	id, err := tdh.ParticipantID(genesisShare)
	if err != nil {
		return secretsharing.Share{}, err
	}
	return secretsharing.Share{ID: id, Value: x}, nil
}

// heldGenesis is the genesis ring as this node holds it.
type heldGenesis struct {
	share  secretsharing.Share
	public group.Element
	ring   *keyringv1.Ring
}

func holding(share secretsharing.Share) (*heldGenesis, error) {
	public := tdh.Group.NewElement().MulGen(share.Value)
	compressed, err := public.MarshalBinaryCompress()
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(compressed)
	ring := &keyringv1.Ring{Id: "genesis-" + hex.EncodeToString(sum[:8]), Public: compressed, Threshold: 1, Genesis: true}
	return &heldGenesis{share: share, public: public, ring: ring}, nil
}

// takeGenesis keeps the genesis key of the genesis.yaml the node found on this boot,
// and reads the genesis share this node holds.
func (srv *server) takeGenesis(ctx context.Context, h service.Host) error {
	if f, ok := service.Get[*genesis.File](h); ok {
		if err := srv.keepGenesis(ctx, f.Key); err != nil {
			return err
		}
	}
	return srv.loadGenesis(ctx)
}

// keepGenesis stores a genesis key as this node's genesis share. A node keeps the
// first it took: what was sealed under it needs it, so a different one is not taken.
func (srv *server) keepGenesis(ctx context.Context, key string) error {
	share, err := parseGenesis(key)
	if err != nil {
		return err
	}
	switch held, err := srv.local.Get(ctx, genesisShare); {
	case errors.Is(err, datastore.ErrNotFound):
		return srv.local.Put(ctx, genesisShare, share)
	case err != nil:
		return err
	case !held.Value.IsEqual(share.Value):
		logger.Errorf("genesis.yaml carries a genesis key other than the one this node keeps; keeping the first")
	}
	return nil
}

// loadGenesis reads the genesis share this node holds, if it holds one.
func (srv *server) loadGenesis(ctx context.Context) error {
	share, err := srv.local.Get(ctx, genesisShare)
	switch {
	case errors.Is(err, datastore.ErrNotFound):
		return nil
	case err != nil:
		return fmt.Errorf("keyring: this node's genesis share: %w", err)
	}
	srv.genesis, err = holding(share)
	return err
}

// genesisRing is the genesis ring as offered, aged from when this node took it.
func (srv *server) genesisRing(ctx context.Context) (*keyringv1.Ring, bool) {
	if srv.genesis == nil {
		return nil, false
	}
	stored, err := srv.local.StoredAt(ctx, genesisShare)
	if err != nil {
		return nil, false
	}
	r := proto.Clone(srv.genesis.ring).(*keyringv1.Ring)
	r.Age = srv.clock.Now().Sub(stored).Nanoseconds()
	return r, true
}

// genesisPartial is this node's partial decryption of a key a client encrypted to
// the genesis ring: the whole of it, since one share is the ring.
func (srv *server) genesisPartial(req *keyringv1.GenesisRequest) (*tdh.Partial, error) {
	if err := validRef(req.GetRef()); err != nil {
		return nil, err
	}
	if srv.genesis == nil || req.GetRing() != srv.genesis.ring.GetId() {
		return nil, fmt.Errorf("this node holds no genesis ring %s: %w", req.GetRing(), ErrNotFound)
	}
	if len(req.GetR()) == 0 {
		return nil, fmt.Errorf("%w: a genesis key needs its encryption", ErrInvalidRef)
	}
	return tdh.PartialDecrypt(srv.genesis.share, &tdh.Wrapping{R: req.GetR()})
}
