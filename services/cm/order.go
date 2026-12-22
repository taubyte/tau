package cm

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"github.com/taubyte/tau/pkg/certificate/acme"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	cmclient "github.com/taubyte/tau/services/cm/client"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// order.go is cm ordering the cloud's certificates: a node asks a cm node for a
// name's certificate, and is handed the newest one kept with its key, or one the
// node leading cm's database orders when none is, minting the key and keeping it
// and then the chain, before handing the node the pair. One due is handed out while
// a renewal is ordered behind it.

// accountKind is the cloud's ACME account key, named by its thumbprint.
type accountKind struct{}

func (accountKind) Mint() ([]byte, error) {
	_, raw, err := acme.MintKey()
	return raw, err
}

func (accountKind) Parse(raw []byte) (crypto.Signer, string, error) {
	key, err := acme.ParseKey(raw)
	if err != nil {
		return nil, "", err
	}
	thumbprint, err := acme.Thumbprint(key)
	if err != nil {
		return nil, "", err
	}
	return key, thumbprint, nil
}

// thumbprint is the cloud's ACME account key's, minted when there is none.
func (s *Store) thumbprint(ctx context.Context) (string, error) {
	if !s.cfg.ACME.Enabled {
		return "", cmclient.ErrDisabled
	}
	if err := s.settled(ctx); err != nil {
		return "", err
	}
	id, _, err := s.account.Current(ctx)
	return id, err
}

// served is the name a request's certificate is ordered and kept under, and the
// project and zone it is proven for when it is outside the cloud's zone.
func (s *Store) served(req *cmv1.ObtainRequest) (string, custom, error) {
	name := cmclient.Normal(req.GetName())
	if s.cfg.InZone(name) {
		return s.cfg.Served(name), custom{}, nil
	}
	zone := cmclient.Normal(req.GetZone())
	if !cmclient.Under(zone, name) {
		return "", custom{}, fmt.Errorf("%w: %s is not in %s", cmclient.ErrNotZone, name, zone)
	}
	return name, custom{project: req.GetProject(), zone: zone}, nil
}

// errElsewhere is an order asked of a node that does not lead cm's database: the
// one that does orders, so the cloud places one order per name.
var errElsewhere = errors.New("cm: the node leading cm's database orders")

// obtain is name's certificate and its key: the newest kept, or one ordered when
// there is none. One due is handed out while a renewal is ordered behind it, and
// still answers while it lasts if the renewal fails. Only the node leading cm's
// database orders: on another, none kept is errElsewhere. d is what the answer was
// read from: the name's issuances.
func (s *Store) obtain(ctx context.Context, name string, owner custom) (*kept, []byte, protocolcache.Depends, error) {
	var d protocolcache.Depends
	if !s.cfg.ACME.Enabled {
		return nil, nil, d, cmclient.ErrDisabled
	}
	k, key, err := s.newestWithKey(ctx, name, &d)
	switch {
	case err == nil:
		if s.due(k.leaf) {
			s.renewBehind(name, owner)
		}
		return k, key, d, nil
	case !errors.Is(err, ErrNotKept):
		return nil, nil, d, err
	case !s.group.IsLeader():
		return nil, nil, d, errElsewhere
	}
	if _, err := s.ordered(name, owner); err != nil {
		return nil, nil, d, err
	}
	k, key, err = s.newestWithKey(ctx, name, &d)
	return k, key, d, err
}

// newestWithKey is name's newest unexpired issuance and its key. An issuance's key
// is kept before it, so one whose key is gone lost it, and is passed over.
func (s *Store) newestWithKey(ctx context.Context, name string, d *protocolcache.Depends) (*kept, []byte, error) {
	d.Listed(certificatesOf(name))
	all, err := s.issuances(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	for _, k := range all {
		key, err := s.secrets.Get(ctx, k.record.GetKey().GetName())
		if errors.Is(err, keyring.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("cm: opening the key of %s: %w", name, err)
		}
		return k, key, nil
	}
	return nil, nil, fmt.Errorf("%w: %s", ErrNotKept, name)
}

// renewBehind orders a renewal of name, once at a time, while the certificate due
// goes on being handed out: here when this node leads cm's database, else by
// asking the node that does for it, which renews behind its answer.
func (s *Store) renewBehind(name string, owner custom) {
	s.mu.Lock()
	if s.renewing[name] || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.renewing[name] = true
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.renewing, name)
			s.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(s.ctx, acme.DefaultTimeout)
		defer cancel()
		req := &cmv1.ObtainRequest{Name: name, Project: owner.project, Zone: owner.zone}
		if _, sent, err := onLeader(ctx, s, nil, req, cmv1connect.NewCertificateServiceClient, cmv1connect.CertificateServiceClient.Obtain); sent {
			if err != nil {
				s.logf("cm: asking the leader to renew %s: %v", name, err)
			}
			return
		}
		if _, err := s.ordered(name, owner); err != nil {
			s.logf("cm: renewing %s: %v", name, err)
		}
	}()
}

// due is a certificate past two thirds of its life.
func (s *Store) due(leaf *x509.Certificate) bool {
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	return leaf.NotAfter.Sub(s.now()) < lifetime/3
}

// ordered is a new issuance of name, one order per name at a time; a project's
// custom zone is proven first. The newest kept after it is the answer.
func (s *Store) ordered(name string, owner custom) (*kept, error) {
	v, err, _ := s.flight.Do(name, func() (any, error) {
		// THE ORDER IS THE CLOUD'S, not the caller's: one caller going away does not
		// abandon what every node holding the name waits on. It ends with the store.
		ctx, cancel := context.WithTimeout(s.ctx, acme.DefaultTimeout)
		defer cancel()
		if owner.project != "" {
			if err := s.prove(ctx, owner.project, owner.zone); err != nil {
				return nil, err
			}
		}
		issuer, err := s.acmeIssuer(ctx)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.custom[name] = owner
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.custom, name)
			s.mu.Unlock()
		}()
		if _, err := issuer.Issue(name); err != nil {
			return nil, err
		}
		return s.newest(ctx, name)
	})
	if err != nil {
		return nil, err
	}
	return v.(*kept), nil
}

// acmeIssuer is this node's issuer, built on first use over the cloud's account.
func (s *Store) acmeIssuer(ctx context.Context) (*acme.Issuer, error) {
	s.issueMu.Lock()
	defer s.issueMu.Unlock()
	if s.issuer != nil {
		return s.issuer, nil
	}
	if err := s.settled(ctx); err != nil {
		return nil, err
	}
	_, account, err := s.account.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("cm: the cloud's ACME account key: %w", err)
	}
	opts := []acme.Option{
		acme.WithClock(s.now),
		acme.WithLogger(s.logf),
	}
	if s.cfg.Challenge == cmclient.ChallengeDNS {
		if s.challenges == nil {
			return nil, cmclient.ErrNoChallenges
		}
		opts = append(opts, acme.WithZone(s.cfg.Zone))
	}
	issuer, err := acme.New(s.cfg.ACME, account, keeper{s}, opts...)
	if err != nil {
		return nil, err
	}
	s.issuer = issuer
	return issuer, nil
}

// keeper is the issuer's Store: the key is kept first, among cm's secrets, and
// only then the chain, so an issuance is never read without its key and the nodes
// caching the name are told once both are. A chain that cannot be kept takes its
// key back out. A DNS-01 answer is presented through dns's challenges.
type keeper struct{ s *Store }

var _ acme.Keeper = keeper{}

// Present and CleanUp are asked only for a name in the zone, which the issuer has
// only when dns's challenges are there to present it.
func (k keeper) Present(ctx context.Context, fqdn, value string) error {
	return k.s.challenges.Present(ctx, fqdn, value)
}

func (k keeper) CleanUp(ctx context.Context, fqdn, value string) error {
	return k.s.challenges.CleanUp(ctx, fqdn, value)
}

// Load is never asked: the store decides what to order itself.
func (keeper) Load(context.Context, string) ([]byte, error) { return nil, acme.ErrMiss }

func (k keeper) Keep(ctx context.Context, name string, blob []byte) error {
	s := k.s
	var chain, key []byte
	for rest := blob; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		switch {
		case block.Type == "CERTIFICATE":
			chain = append(chain, pem.EncodeToMemory(block)...)
		case strings.HasSuffix(block.Type, "PRIVATE KEY"):
			key = pem.EncodeToMemory(block)
		}
	}
	if chain == nil || key == nil {
		return errors.New("cm: an issuance holds no chain or no key")
	}
	defer clear(key)
	ref := &cmv1.SecretRef{Name: leafPrefix + issuanceID()}
	if err := s.secrets.Set(ctx, leafKey, ref.Name, key); err != nil {
		return fmt.Errorf("cm: keeping the key of %s: %w", name, err)
	}
	rec := &cmv1.Issued{Name: name, Chain: chain, Key: ref}
	s.mu.Lock()
	if owner, ok := s.custom[name]; ok {
		rec.Project, rec.Zone = owner.project, owner.zone
	}
	s.mu.Unlock()
	if err := s.keep(ctx, rec); err != nil {
		return errors.Join(err, s.secrets.Delete(ctx, ref.Name))
	}
	return nil
}

func issuanceID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}
