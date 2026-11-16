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
	"slices"
	"strings"
	"time"

	"github.com/taubyte/tau/pkg/certificate/acme"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/secrets"
)

// order.go is a cm node ordering the cloud's certificates (D46): a node asks for a
// name's certificate, and the cm node it asks hands it the newest one kept with its
// key, or orders one when none is, minting the key and keeping the chain and then
// the key, before handing the node the pair. One due is handed out while a renewal
// is ordered behind it.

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
		return "", ErrDisabled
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
	name := normal(req.GetName())
	if s.cfg.inZone(name) {
		return s.cfg.served(name), custom{}, nil
	}
	zone := normal(req.GetZone())
	if !under(zone, name) {
		return "", custom{}, fmt.Errorf("%w: %s is not in %s", ErrNotZone, name, zone)
	}
	return name, custom{project: req.GetProject(), zone: zone}, nil
}

// obtain is name's certificate and its key: the newest kept whose key is kept too,
// or one this node orders when there is none and none is on its way. One due is handed out while a renewal
// is ordered behind it, and still answers while it lasts if the renewal fails. d is
// what the answer was read from: the name's issuances, and the key of each newer
// one whose key is not kept yet, so its arrival is told.
func (s *Store) obtain(ctx context.Context, name string, owner custom) (*kept, []byte, protocolcache.Depends, error) {
	var d protocolcache.Depends
	if !s.cfg.ACME.Enabled {
		return nil, nil, d, ErrDisabled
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
	}
	if _, err := s.ordered(name, owner); err != nil {
		return nil, nil, d, err
	}
	k, key, err = s.newestWithKey(ctx, name, &d)
	return k, key, d, err
}

// keyArrival is how long an issuance whose key has not arrived holds off another
// order of its name. The key follows the chain from the node that ordered it; past
// this, that node is taken to have died between the two.
const keyArrival = time.Minute

// newestWithKey is name's newest unexpired issuance whose key is kept, and that key.
// A newer one whose key is not kept yet is being kept: its key is noted in d. With
// none kept, one whose key is on its way is ErrKeyPending, not a reason to order.
func (s *Store) newestWithKey(ctx context.Context, name string, d *protocolcache.Depends) (*kept, []byte, error) {
	d.Listed(certPrefix + name + "/")
	keys, err := s.db.List(ctx, certPrefix+name+"/")
	if err != nil {
		return nil, nil, fmt.Errorf("cm: listing %s: %w", name, err)
	}
	slices.Sort(keys)
	var pending bool
	for i := len(keys) - 1; i >= 0; i-- {
		blob, err := s.db.Get(ctx, keys[i])
		if err != nil {
			continue
		}
		k, err := parseIssued(blob)
		if err != nil || !s.now().Before(k.leaf.NotAfter) {
			continue
		}
		secret := k.record.GetKey().GetName()
		key, err := s.secrets.Get(ctx, secret)
		if errors.Is(err, secrets.ErrNotFound) {
			d.Listed(sealedRoot + secret + "/")
			pending = pending || s.now().Before(time.Unix(k.record.GetKeptAt(), 0).Add(keyArrival))
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("cm: opening the key of %s: %w", name, err)
		}
		return k, key, nil
	}
	if pending {
		return nil, nil, fmt.Errorf("%w: %s", ErrKeyPending, name)
	}
	return nil, nil, fmt.Errorf("%w: %s", ErrNotKept, name)
}

// renewBehind orders a renewal of name for the store, once at a time, while the
// certificate due goes on being handed out.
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

// ordered is a new issuance of name, one order per name at a time on this node; a
// project's custom zone is proven first. The newest kept after it is the answer:
// this order's, or one another cm node kept meanwhile.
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
	if s.cfg.Challenge == ChallengeDNS {
		if s.challenges == nil {
			return nil, ErrNoChallenges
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

// keeper is the issuer's Store (D46): the chain is kept first, and only then a copy
// of the key among cm's secrets, the key held in memory until it is. A key that
// cannot be kept takes its chain back out, so no issuance stays without its key. An
// issuance is handed out only once its key is kept, so the nodes caching the name
// are told once both are. A DNS-01 answer is presented through dns's challenges.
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
	rec := &cmv1.Issued{Name: name, Chain: chain, Key: ref}
	s.mu.Lock()
	if owner, ok := s.custom[name]; ok {
		rec.Project, rec.Zone = owner.project, owner.zone
	}
	s.mu.Unlock()
	kept, err := s.keep(ctx, rec)
	if err != nil {
		return err
	}
	if err := s.secrets.Set(ctx, leafKey, ref.Name, key); err != nil {
		return errors.Join(fmt.Errorf("cm: keeping the key of %s: %w", name, err), s.db.Delete(ctx, kept))
	}
	return nil
}

func issuanceID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}
