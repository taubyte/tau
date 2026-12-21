// The domain half of the cm service: proving a custom domain is a project's.
//
// The cloud signs a claim over (fqdn, project) (claim.go). The owner publishes the
// token as a TXT record under a label of the project's own, `<label>.<fqdn>`; the
// name is the project's once a lookup there returns a token this cloud signed for
// that pair. Nobody else can produce one, so the record proves control of the zone.
//
// # One signing key for the cloud
//
// Every cm node signs with the cloud's domain key, DomainSecret: the one the
// cloud's genesis.yaml gives cm when an operator brings one, else one the first cm
// node needing it mints, kept sealed among cm's secrets, one secret per version. A
// token verifies against every version kept, so a claim made before a newer one
// still proves.
//
// # Checked at deploy and at issuance, per zone
//
// Each check records its outcome as the (zone, project) row of proofs; serving
// reads the standing and never looks DNS up. A name under a proven
// zone needs no record of its own, but the zone's record is checked again,
// so a domain released is lost at its next deploy or renewal and the next
// owner's proof takes it. Another project's names under it are refused.
package cm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/samyfodil/musql/boost"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// DomainSecret is the name the cloud's domain key's versions are kept under, an EC
// P-256 private key in PEM.
const DomainSecret = "domain-key"

// ErrBadClaim is a claim asked for something that cannot be claimed.
var ErrBadClaim = cmclient.ErrBadClaim

// Resolver looks a TXT record up. net.DefaultResolver is one.
type Resolver interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

// domainKey is one version of the cloud's domain key: its private half as it is
// kept and its public half, both PEM, named by a digest of the public.
type domainKey struct {
	private []byte
	public  []byte
}

type domainKind struct{}

func (domainKind) Mint() ([]byte, error) { return NewDomainKey() }

func (domainKind) Parse(raw []byte) (domainKey, string, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return domainKey{}, "", errors.New("not PEM")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return domainKey{}, "", err
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return domainKey{}, "", err
	}
	sum := sha256.Sum256(der)
	return domainKey{private: slices.Clone(raw), public: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})}, hex.EncodeToString(sum[:8]), nil
}

// NewDomainKey is a fresh domain key, as it is kept: what cm mints when the cloud
// brings none, and what spore-drive generates with a cloud's configuration.
func NewDomainKey() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// signingKey is the cloud's newest domain key, private and public halves.
func (s *Store) signingKey(ctx context.Context) ([]byte, []byte, error) {
	if err := s.settled(ctx); err != nil {
		return nil, nil, err
	}
	_, key, err := s.domain.Current(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("cm: reading the domain key: %w", err)
	}
	return key.private, key.public, nil
}

// claim signs (fqdn, project) with the cloud's key.
func (s *Store) claim(ctx context.Context, fqdn, project string) (*cmv1.DomainClaim, error) {
	fqdn = cmclient.Normal(fqdn)
	id, err := asProject(project)
	if fqdn == "" || err != nil {
		return nil, ErrBadClaim
	}
	private, _, err := s.signingKey(ctx)
	if err != nil {
		return nil, err
	}
	token, err := signClaim(private, id, fqdn)
	if err != nil {
		return nil, err
	}
	return &cmv1.DomainClaim{Entry: claimEntry(id, fqdn), Type: "txt", Token: token}, nil
}

// keys is the public half of every version of the cloud's domain key.
func (s *Store) keys(ctx context.Context) ([][]byte, error) {
	if err := s.settled(ctx); err != nil {
		return nil, err
	}
	all, err := s.domain.All(ctx)
	if err != nil {
		return nil, fmt.Errorf("cm: reading the domain key: %w", err)
	}
	out := make([][]byte, len(all))
	for i, k := range all {
		out[i] = k.public
	}
	return out, nil
}

// Prove is nil when fqdn's TXT record carries a claim for project signed by
// one of keys.
func Prove(ctx context.Context, r Resolver, keys [][]byte, project, fqdn string) error {
	fqdn = cmclient.Normal(fqdn)
	id, err := asProject(project)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", cmclient.ErrUnproven, fqdn, err)
	}
	entry := claimEntry(id, fqdn)
	if len(keys) == 0 {
		return fmt.Errorf("%w: %s: this cloud holds no key to check %s against", cmclient.ErrUnproven, fqdn, entry)
	}
	records, err := r.LookupTXT(ctx, entry)
	if err != nil {
		return fmt.Errorf("%w: %s: no TXT record at %s: %w", cmclient.ErrUnproven, fqdn, entry, err)
	}
	address := claimAddress(id, fqdn)
	for _, token := range records {
		for _, key := range keys {
			if at, err := claimed(token, key); err == nil && at == address {
				return nil
			}
		}
	}
	return fmt.Errorf("%w: %s: the TXT record at %s carries no claim this cloud signed", cmclient.ErrUnproven, fqdn, entry)
}

// The outcomes a check records.
const (
	outcomeProven = "proven"
	outcomeLost   = "lost"
)

// provenOwner is the project a zone stands proven for now: the latest check of
// each (zone, project) is its row of proofs, and one commit decides each, so no
// two projects stand proven on one zone. Were two ever, the one proven first owns
// it, the project id breaking a tie, so every node reads the same owner.
func (s *Store) provenOwner(ctx context.Context, zone string) (string, bool, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return "", false, err
	}
	var owner string
	err := s.db.Reads().QueryRow(ctx, `SELECT project FROM proofs WHERE zone = ? AND outcome = ? ORDER BY at, project LIMIT 1`, zone, outcomeProven).Scan(&owner)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("cm: reading the proofs of %s: %w", zone, err)
	}
	return owner, true, nil
}

// record writes one outcome, as the pair's standing. A proof stands only while no
// other project stands proven on the zone or one above it, read in the commit that
// writes it: two projects proving one zone at once, the second is refused.
func (s *Store) record(ctx context.Context, zone, project, outcome string) error {
	return s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		if outcome == outcomeProven {
			for _, z := range ancestors(zone) {
				var other string
				err := tx.QueryRow(ctx, `SELECT project FROM proofs WHERE zone = ? AND outcome = ? AND project != ? LIMIT 1`, z, outcomeProven, project).Scan(&other)
				switch {
				case err == nil:
					return nil, fmt.Errorf("%w: %s: %s is proven to be another project's", cmclient.ErrUnproven, zone, z)
				case !errors.Is(err, sql.ErrNoRows):
					return nil, err
				}
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO proofs (zone, project, outcome, at) VALUES (?, ?, ?, ?)
			ON CONFLICT (zone, project) DO UPDATE SET outcome = excluded.outcome, at = excluded.at`, zone, project, outcome, s.now().UnixNano())
		return nil, err
	})
}

// ancestors is fqdn's zones from the top down, ending with fqdn; a bare
// top-level label is no one's to prove.
func ancestors(fqdn string) []string {
	labels := strings.Split(fqdn, ".")
	var out []string
	for i := len(labels) - 2; i >= 0; i-- {
		out = append(out, strings.Join(labels[i:], "."))
	}
	return out
}

// prove is nil when fqdn is project's, and it is asked only when a deploy
// publishes the name or a certificate for it is issued. The topmost zone
// proven above or at fqdn decides: another project's is a refusal, the
// project's own is the record checked, and with none fqdn's own record is.
// Every outcome is recorded, so a record gone is the zone lost.
func (s *Store) prove(ctx context.Context, project, fqdn string) error {
	fqdn = cmclient.Normal(fqdn)
	if _, err := asProject(project); err != nil || fqdn == "" {
		return fmt.Errorf("%w: %s: project %q", cmclient.ErrUnproven, fqdn, project)
	}
	zone, held := fqdn, false
	for _, z := range ancestors(fqdn) {
		owner, ok, err := s.provenOwner(ctx, z)
		if err != nil {
			return err
		}
		if ok {
			if owner != project {
				return fmt.Errorf("%w: %s: %s is proven to be another project's", cmclient.ErrUnproven, fqdn, z)
			}
			zone, held = z, true
			break
		}
	}
	keys, err := s.keys(ctx)
	if err != nil {
		return err
	}
	if err := Prove(ctx, s.resolver, keys, project, zone); err != nil {
		if held {
			if rerr := s.record(ctx, zone, project, outcomeLost); rerr != nil {
				return errors.Join(err, rerr)
			}
		}
		return err
	}
	return s.record(ctx, zone, project, outcomeProven)
}

func (h handler) Claim(ctx context.Context, req *connect.Request[cmv1.ClaimRequest]) (*connect.Response[cmv1.DomainClaim], error) {
	c, err := h.s.claim(ctx, req.Msg.GetFqdn(), req.Msg.GetProject())
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(c), nil
}

// Prove records the outcome of the check it makes, so it is made by the node
// leading cm's database.
func (h handler) Prove(ctx context.Context, req *connect.Request[cmv1.ClaimRequest]) (*connect.Response[cmv1.Empty], error) {
	if res, sent, err := onLeader(ctx, h.s, req.Header(), req.Msg, cmv1connect.NewDomainServiceClient, cmv1connect.DomainServiceClient.Prove); sent {
		return res, err
	}
	if err := h.s.prove(ctx, req.Msg.GetProject(), req.Msg.GetFqdn()); err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&cmv1.Empty{}), nil
}
