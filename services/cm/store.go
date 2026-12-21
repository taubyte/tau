package cm

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"github.com/samyfodil/musql/boost"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// store.go is the certificates table: one row per issuance, named by the secret
// holding its key, so two issuances of a name never overwrite each other.

// kept is one issuance as stored, with its leaf parsed.
type kept struct {
	record *cmv1.Issued
	leaf   *x509.Certificate
}

func parseRecord(rec *cmv1.Issued) (*kept, error) {
	block, _ := pem.Decode(rec.GetChain())
	if block == nil {
		return nil, errors.New("cm: an issuance holds no chain")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	return &kept{record: rec, leaf: leaf}, nil
}

// issuances is name's unexpired issuances, the one expiring last first.
func (s *Store) issuances(ctx context.Context, name string) ([]*kept, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.db.Reads().Query(ctx, `SELECT secret, not_after, chain, project, zone, kept_at FROM certificates
		WHERE name = ? AND not_after > ? ORDER BY not_after DESC, secret DESC`, name, s.now().Unix())
	if err != nil {
		return nil, fmt.Errorf("cm: listing %s: %w", name, err)
	}
	defer rows.Close()
	var (
		out              []*kept
		secret, chain    string
		project, zone    string
		notAfter, keptAt int64
	)
	for rows.Next(&secret, &notAfter, &chain, &project, &zone, &keptAt) {
		k, err := parseRecord(&cmv1.Issued{Name: name, Chain: []byte(chain), Key: &cmv1.SecretRef{Name: secret}, NotAfter: notAfter, Project: project, Zone: zone, KeptAt: keptAt})
		if err != nil || !s.now().Before(k.leaf.NotAfter) {
			continue
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// newest is the issuance of name expiring last.
func (s *Store) newest(ctx context.Context, name string) (*kept, error) {
	all, err := s.issuances(ctx, name)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrNotKept, name)
	}
	return all[0], nil
}

// keep stores one issuance's chain, its key already kept among cm's secrets, and
// drops the name's expired issuances and their keys. A name outside the cloud's
// zone is ordered only once proven, so it is checked to be under its zone here.
func (s *Store) keep(ctx context.Context, rec *cmv1.Issued) error {
	name := cmclient.Normal(rec.GetName())
	if !s.cfg.InZone(name) && !cmclient.Under(cmclient.Normal(rec.GetZone()), name) {
		return fmt.Errorf("%w: %s is not in %s", cmclient.ErrNotZone, name, s.cfg.Zone)
	}
	k, err := parseRecord(rec)
	if err != nil {
		return err
	}
	if err := k.leaf.VerifyHostname(strings.Replace(name, "*", "x", 1)); err != nil {
		return fmt.Errorf("cm: the chain kept for %s does not name it: %w", name, err)
	}
	secret := rec.GetKey().GetName()
	if secret == "" {
		return errors.New("cm: an issuance names no secret holding its key")
	}
	if err := s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		_, err := tx.Exec(ctx, `INSERT INTO certificates (name, secret, not_after, chain, project, zone, kept_at) VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (name, secret) DO UPDATE SET not_after = excluded.not_after, chain = excluded.chain, project = excluded.project, zone = excluded.zone, kept_at = excluded.kept_at`,
			name, secret, k.leaf.NotAfter.Unix(), string(rec.GetChain()), rec.GetProject(), rec.GetZone(), s.now().Unix())
		return []string{certificateKey(name, secret)}, err
	}); err != nil {
		return err
	}
	s.prune(ctx, name)
	return nil
}

// prune drops name's expired issuances and their keys. What fails stays, for the
// next issuance to drop.
func (s *Store) prune(ctx context.Context, name string) {
	rows, err := s.db.Reads().Query(ctx, `SELECT secret FROM certificates WHERE name = ? AND not_after <= ?`, name, s.now().Unix())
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
			_, err := tx.Exec(ctx, `DELETE FROM certificates WHERE name = ? AND secret = ?`, name, secret)
			return nil, err
		})
	}
}
