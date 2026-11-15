package cm

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
)

// store.go is the keys this service writes: one per issuance, carrying its
// own id, so no two writers share a key (AGENTS.md, "Designing around kvdb").

const certPrefix = "/cert/"

// kept is one issuance as stored, with its leaf parsed.
type kept struct {
	record *cmv1.Issued
	leaf   *x509.Certificate
}

func certKey(name string, notAfter time.Time, id string) string {
	return fmt.Sprintf("%s%s/%020d/%s", certPrefix, name, notAfter.Unix(), id)
}

func parseIssued(blob []byte) (*kept, error) {
	var rec cmv1.Issued
	if err := proto.Unmarshal(blob, &rec); err != nil {
		return nil, err
	}
	return parseRecord(&rec)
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

// newest is the issuance of name expiring last.
func (s *Store) newest(ctx context.Context, name string) (*kept, error) {
	keys, err := s.db.List(ctx, certPrefix+name+"/")
	if err != nil {
		return nil, fmt.Errorf("cm: listing %s: %w", name, err)
	}
	slices.Sort(keys)
	for i := len(keys) - 1; i >= 0; i-- {
		blob, err := s.db.Get(ctx, keys[i])
		if err != nil {
			continue
		}
		k, err := parseIssued(blob)
		if err != nil || !s.now().Before(k.leaf.NotAfter) {
			continue
		}
		return k, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrNotKept, name)
}

// keep stores one issuance's chain under a key of its own, which it answers with, and
// drops the name's expired issuances and their keys. A name outside the cloud's zone
// is ordered only once proven, so it is checked to be under its zone here.
func (s *Store) keep(ctx context.Context, rec *cmv1.Issued) (string, error) {
	name := normal(rec.GetName())
	if !s.cfg.inZone(name) && !under(normal(rec.GetZone()), name) {
		return "", fmt.Errorf("%w: %s is not in %s", ErrNotZone, name, s.cfg.Zone)
	}
	k, err := parseRecord(rec)
	if err != nil {
		return "", err
	}
	if err := k.leaf.VerifyHostname(strings.Replace(name, "*", "x", 1)); err != nil {
		return "", fmt.Errorf("cm: the chain kept for %s does not name it: %w", name, err)
	}
	ref := rec.GetKey()
	if ref.GetName() == "" {
		return "", errors.New("cm: an issuance names no secret holding its key")
	}
	blob, err := proto.Marshal(&cmv1.Issued{Name: name, Chain: rec.GetChain(), Key: ref, NotAfter: k.leaf.NotAfter.Unix(), Project: rec.GetProject(), Zone: rec.GetZone(), KeptAt: s.now().Unix()})
	if err != nil {
		return "", err
	}
	key := certKey(name, k.leaf.NotAfter, ref.GetName())
	if err := s.db.Put(ctx, key, blob); err != nil {
		return "", err
	}
	s.prune(ctx, name)
	return key, nil
}

// prune drops name's expired issuances and their keys. What fails stays, for the
// next issuance to drop.
func (s *Store) prune(ctx context.Context, name string) {
	keys, err := s.db.List(ctx, certPrefix+name+"/")
	if err != nil {
		return
	}
	for _, key := range keys {
		blob, err := s.db.Get(ctx, key)
		if err != nil {
			continue
		}
		k, err := parseIssued(blob)
		if err != nil || s.now().Before(k.leaf.NotAfter) {
			continue
		}
		if err := s.secrets.Delete(ctx, k.record.GetKey().GetName()); err == nil {
			s.db.Delete(ctx, key)
		}
	}
}
