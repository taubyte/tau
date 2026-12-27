package cm

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/samyfodil/musql/boost"

	"github.com/taubyte/tau/pkg/certificate/acme"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	cmclient "github.com/taubyte/tau/services/cm/client"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// held.go is a project's certificates: one the project declares, kept by the project
// and the certificate's id in the held table, one row per issuance named by the
// secret holding its key, which is sealed among cm's secrets as the cloud's own are.
// An ordered one is ordered for exactly the names a deployment declares, each zone
// proven the project's first, and served while it names exactly those. An uploaded
// one is checked when it is uploaded: its key is its leaf's, it is valid, and it
// covers every name asked. The newest upload is the one served, while it covers the
// names a deployment declares.

// declared is a project's certificate as a request names it.
type declared struct {
	project, id string
	provided    bool
	// names are sorted, and zones the distinct zones they are in.
	names, zones []string
	req          *cmv1.ObtainRequest
}

func declaredOf(req *cmv1.ObtainRequest) (declared, error) {
	ref := req.GetCertificate()
	project, err := asProject(ref.GetProject())
	if err != nil || ref.GetId() == "" {
		return declared{}, fmt.Errorf("%w: project %q, certificate %q", cmclient.ErrBadCertificate, ref.GetProject(), ref.GetId())
	}
	d := declared{project: project, id: ref.GetId(), provided: req.GetProvided(), req: req}
	for _, n := range req.GetNames() {
		name, zone := cmclient.Normal(n.GetName()), cmclient.Normal(n.GetZone())
		if !d.provided && !cmclient.Under(zone, strings.TrimPrefix(name, "*.")) {
			return declared{}, fmt.Errorf("%w: %s is not in %q", cmclient.ErrBadCertificate, name, zone)
		}
		d.names = append(d.names, name)
		if zone != "" {
			d.zones = append(d.zones, zone)
		}
	}
	slices.Sort(d.names)
	d.names = slices.Compact(d.names)
	slices.Sort(d.zones)
	d.zones = slices.Compact(d.zones)
	if !d.provided && len(d.names) == 0 {
		return declared{}, fmt.Errorf("%w: certificate %s names nothing to order", cmclient.ErrBadCertificate, d.id)
	}
	return d, nil
}

// key is what an order for d is placed and kept under: the certificate and its
// names, so a deployment declaring other names is its own order.
func (d declared) key() string { return heldOf(d.project, d.id) + strings.Join(d.names, ",") }

func (d declared) String() string { return "certificate " + d.id + " of project " + d.project }

// obtainFor is d's certificate and its key, and what the answer was read from: d's
// issuances. An ordered one is ordered when none is kept, on the node leading cm's
// database, and renewed behind one due.
func (s *Store) obtainFor(ctx context.Context, d declared) (*kept, []byte, protocolcache.Depends, error) {
	var deps protocolcache.Depends
	if d.provided {
		k, key, err := s.uploadedFor(ctx, d, &deps)
		return k, key, deps, err
	}
	if !s.cfg.ACME.Enabled {
		return nil, nil, deps, cmclient.ErrDisabled
	}
	k, key, err := s.orderedOf(ctx, d, &deps)
	switch {
	case err == nil:
		if s.due(k.leaf) {
			s.renewBehind(d.key(), d.req)
		}
		return k, key, deps, nil
	case !errors.Is(err, ErrNotKept):
		return nil, nil, deps, err
	case !s.group.IsLeader():
		return nil, nil, deps, errElsewhere
	}
	if err := s.orderedFor(d); err != nil {
		return nil, nil, deps, err
	}
	k, key, err = s.orderedOf(ctx, d, &deps)
	return k, key, deps, err
}

// orderedOf is d's newest ordered issuance naming exactly its names, and its key.
func (s *Store) orderedOf(ctx context.Context, d declared, deps *protocolcache.Depends) (*kept, []byte, error) {
	deps.Listed(heldOf(d.project, d.id))
	all, err := s.held(ctx, d.project, d.id)
	if err != nil {
		return nil, nil, err
	}
	for _, k := range all {
		if k.record.GetProvided() || !slices.Equal(k.record.GetNames(), d.names) {
			continue
		}
		key, ok, err := s.keyOf(ctx, k)
		if err != nil {
			return nil, nil, fmt.Errorf("cm: opening the key of %s: %w", d, err)
		}
		if ok {
			return k, key, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: %s for %s", ErrNotKept, d, strings.Join(d.names, ", "))
}

// uploadedFor is d's newest upload and its key, refused when it does not cover
// every one of d's names.
func (s *Store) uploadedFor(ctx context.Context, d declared, deps *protocolcache.Depends) (*kept, []byte, error) {
	deps.Listed(heldOf(d.project, d.id))
	all, err := s.held(ctx, d.project, d.id)
	if err != nil {
		return nil, nil, err
	}
	for _, k := range all {
		if !k.record.GetProvided() {
			continue
		}
		if missing := cmclient.Uncovered(k.leaf, d.names); len(missing) > 0 {
			return nil, nil, fmt.Errorf("%w: the newest upload of %s does not cover %s: upload one that does", ErrNotKept, d, strings.Join(missing, ", "))
		}
		key, ok, err := s.keyOf(ctx, k)
		if err != nil {
			return nil, nil, fmt.Errorf("cm: opening the key of %s: %w", d, err)
		}
		if ok {
			return k, key, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: %s is provided, and nothing is uploaded for it: upload it through control", ErrNotKept, d)
}

// keyOf is an issuance's key. A key is kept before its issuance, so one whose key
// is gone lost it, and is passed over.
func (s *Store) keyOf(ctx context.Context, k *kept) ([]byte, bool, error) {
	key, err := s.secrets.Get(ctx, k.record.GetKey().GetName())
	switch {
	case errors.Is(err, keyring.ErrNotFound):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	return key, true, nil
}

// orderedFor is a new issuance of d, one order per certificate and names at a time,
// each of its zones proven the project's first.
func (s *Store) orderedFor(d declared) error {
	_, err, _ := s.flight.Do(d.key(), func() (any, error) {
		ctx, cancel := context.WithTimeout(s.ctx, acme.DefaultTimeout)
		defer cancel()
		for _, zone := range d.zones {
			if err := s.prove(ctx, d.project, zone); err != nil {
				return nil, err
			}
		}
		issuer, err := s.acmeIssuer(ctx)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.ordering[d.key()] = d
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.ordering, d.key())
			s.mu.Unlock()
		}()
		_, err = issuer.IssueFor(d.key(), d.names...)
		return nil, err
	})
	return err
}

// held is the unexpired issuances of a project's certificate, the newest kept first.
func (s *Store) held(ctx context.Context, project, id string) ([]*kept, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.db.Reads().Query(ctx, `SELECT secret, provided, not_after, chain, kept_at FROM held
		WHERE project = ? AND certificate = ? AND not_after > ? ORDER BY kept_at DESC, not_after DESC, secret DESC`, project, id, s.now().Unix())
	if err != nil {
		return nil, fmt.Errorf("cm: listing certificate %s of project %s: %w", id, project, err)
	}
	defer rows.Close()
	var (
		out              []*kept
		secret, chain    string
		provided         bool
		notAfter, keptAt int64
	)
	for rows.Next(&secret, &provided, &notAfter, &chain, &keptAt) {
		k, err := parseRecord(&cmv1.Issued{
			Chain: []byte(chain), Key: &cmv1.SecretRef{Name: secret}, NotAfter: notAfter, KeptAt: keptAt,
			Certificate: &cmv1.CertificateRef{Project: project, Id: id}, Provided: provided,
		})
		if err != nil || !s.now().Before(k.leaf.NotAfter) {
			continue
		}
		k.record.Names = namesOf(k.leaf)
		out = append(out, k)
	}
	return out, rows.Err()
}

// newestHeld is a project certificate's newest upload, or its newest order.
func (s *Store) newestHeld(ctx context.Context, ref *cmv1.CertificateRef, provided bool) (*kept, error) {
	project, err := asProject(ref.GetProject())
	if err != nil || ref.GetId() == "" {
		return nil, fmt.Errorf("%w: project %q, certificate %q", cmclient.ErrBadCertificate, ref.GetProject(), ref.GetId())
	}
	all, err := s.held(ctx, project, ref.GetId())
	if err != nil {
		return nil, err
	}
	for _, k := range all {
		if k.record.GetProvided() == provided {
			return k, nil
		}
	}
	return nil, fmt.Errorf("%w: certificate %s of project %s", ErrNotKept, ref.GetId(), project)
}

// namesOf is what a leaf names, normalised and sorted.
func namesOf(leaf *x509.Certificate) []string {
	out := make([]string, len(leaf.DNSNames))
	for i, n := range leaf.DNSNames {
		out[i] = cmclient.Normal(n)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// upload keeps a provided certificate of a project: refused unless its key is its
// leaf's, the leaf is valid now, and it covers every one of the names asked.
func (s *Store) upload(ctx context.Context, req *cmv1.UploadRequest) (*kept, error) {
	ref := req.GetCertificate()
	project, err := asProject(ref.GetProject())
	if err != nil || ref.GetId() == "" {
		return nil, fmt.Errorf("%w: project %q, certificate %q", cmclient.ErrBadCertificate, ref.GetProject(), ref.GetId())
	}
	d := declared{project: project, id: ref.GetId(), provided: true}
	for _, n := range req.GetNames() {
		d.names = append(d.names, cmclient.Normal(n))
	}
	slices.Sort(d.names)
	d.names = slices.Compact(d.names)
	chain, _, err := cmclient.Fit(req.GetChain(), req.GetKey(), d.names, s.now())
	if err != nil {
		return nil, err
	}
	return s.keepFor(ctx, d, chain, req.GetKey(), true)
}

// keepFor keeps one issuance of a project's certificate: refused unless its leaf
// covers every one of d's names; its key first, sealed, and then its chain, after
// which the certificate's expired issuances and their keys are dropped.
func (s *Store) keepFor(ctx context.Context, d declared, chain, key []byte, provided bool) (*kept, error) {
	k, err := parseRecord(&cmv1.Issued{Chain: chain})
	if err != nil {
		return nil, err
	}
	if missing := cmclient.Uncovered(k.leaf, d.names); len(missing) > 0 {
		return nil, fmt.Errorf("%w: %s does not cover %s", cmclient.ErrUnfit, d, strings.Join(missing, ", "))
	}
	ref := &cmv1.SecretRef{Name: leafPrefix + issuanceID()}
	if err := s.secrets.Set(ctx, leafKey, ref.Name, key); err != nil {
		return nil, fmt.Errorf("cm: keeping the key of %s: %w", d, err)
	}
	keptAt, uploaded := s.now().Unix(), 0
	if provided {
		uploaded = 1
	}
	if err := s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		_, err := tx.Exec(ctx, `INSERT INTO held (project, certificate, secret, provided, not_after, chain, kept_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			d.project, d.id, ref.Name, uploaded, k.leaf.NotAfter.Unix(), string(chain), keptAt)
		return []string{heldKey(d.project, d.id, ref.Name)}, err
	}); err != nil {
		next := "order"
		if provided {
			next = "upload"
		}
		return nil, s.unkept(ctx, d.String(), ref.Name, next, err)
	}
	s.pruneHeld(ctx, d.project, d.id)
	k.record = &cmv1.Issued{
		Chain: chain, Key: ref, NotAfter: k.leaf.NotAfter.Unix(), KeptAt: keptAt,
		Certificate: &cmv1.CertificateRef{Project: d.project, Id: d.id}, Names: namesOf(k.leaf), Provided: provided,
	}
	return k, nil
}

// pruneHeld drops a project certificate's expired issuances and their keys. What
// fails stays, for the next issuance to drop.
func (s *Store) pruneHeld(ctx context.Context, project, id string) {
	rows, err := s.db.Reads().Query(ctx, `SELECT secret FROM held WHERE project = ? AND certificate = ? AND not_after <= ?`, project, id, s.now().Unix())
	if err != nil {
		return
	}
	var expired []string
	var secret string
	for rows.Next(&secret) {
		expired = append(expired, secret)
	}
	rows.Close()
	for _, secret := range expired {
		if err := s.secrets.Delete(ctx, secret); err != nil {
			continue
		}
		s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
			_, err := tx.Exec(ctx, `DELETE FROM held WHERE project = ? AND certificate = ? AND secret = ?`, project, id, secret)
			return nil, err
		})
	}
}
