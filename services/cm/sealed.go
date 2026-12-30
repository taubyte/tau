package cm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/samyfodil/musql/boost"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/raftsql"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// sealed is cm's sealed secrets, rows of the sealed table: the keyring client's
// Store. What its Secrets hands it is the keyring's sealed message, kept one column
// per field. A node that does not lead cm's database hands each write to the one
// that does (SealedService), so any cm node sets a secret.
type sealed struct{ s *Store }

var _ keyring.Store = sealed{}

func decodeSealed(raw []byte) (*keyringv1.Sealed, error) {
	v := new(keyringv1.Sealed)
	if err := v.UnmarshalVT(raw); err != nil {
		return nil, fmt.Errorf("cm: a sealed secret: %w", err)
	}
	return v, nil
}

// querier is what a secret is read through: the database, or a commit.
type querier interface {
	QueryRow(context.Context, string, ...any) *boost.Row
}

// read is the secret called name; ErrNotFound when it is not set.
func read(ctx context.Context, q querier, name string) (*keyringv1.Sealed, error) {
	var (
		owner, key, copyID, ring                string
		version                                 int64
		nonce, ciphertext, genesisR, genesisKey []byte
	)
	err := q.QueryRow(ctx, `SELECT owner, key, version, copy, ring, nonce, ciphertext, genesis_r, genesis_key FROM sealed WHERE name = ?`, name).
		Scan(&owner, &key, &version, &copyID, &ring, &nonce, &ciphertext, &genesisR, &genesisKey)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, keyring.ErrNotFound
	case err != nil:
		return nil, err
	}
	return &keyringv1.Sealed{
		Key: &keyringv1.KeyRef{Owner: owner, Name: strings.Split(key, "/")}, Version: uint64(version), Copy: copyID, Ring: ring,
		Nonce: nonce, Ciphertext: ciphertext, GenesisR: genesisR, GenesisKey: genesisKey,
	}, nil
}

func (st sealed) Get(ctx context.Context, name string) ([]byte, error) {
	if ok, err := st.s.ready(ctx); err != nil || !ok {
		if err == nil {
			err = keyring.ErrNotFound
		}
		return nil, err
	}
	v, err := read(ctx, st.s.db.Reads(), name)
	if err != nil {
		return nil, err
	}
	return v.MarshalVT()
}

func (st sealed) Put(ctx context.Context, name string, raw []byte) error {
	v, err := decodeSealed(raw)
	if err != nil {
		return err
	}
	return st.write(ctx, func() error { return st.put(ctx, name, v) }, func(c cmv1connect.SealedServiceClient) error {
		_, err := c.Put(ctx, raftsql.Sent(&cmv1.SealedPut{Name: name, Sealed: v}))
		return err
	})
}

func (st sealed) Replace(ctx context.Context, name string, old, raw []byte) error {
	was, err := decodeSealed(old)
	if err != nil {
		return err
	}
	v, err := decodeSealed(raw)
	if err != nil {
		return err
	}
	return st.write(ctx, func() error { return st.replace(ctx, name, was, v) }, func(c cmv1connect.SealedServiceClient) error {
		_, err := c.Replace(ctx, raftsql.Sent(&cmv1.SealedReplace{Name: name, Old: was, Sealed: v}))
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			return keyring.ErrChanged
		}
		return err
	})
}

func (st sealed) Delete(ctx context.Context, name string) error {
	return st.write(ctx, func() error { return st.delete(ctx, name) }, func(c cmv1connect.SealedServiceClient) error {
		_, err := c.Delete(ctx, raftsql.Sent(&cmv1.SealedName{Name: name}))
		return err
	})
}

// List is the names starting with prefix, sorted.
func (st sealed) List(ctx context.Context, prefix string) ([]string, error) {
	if ok, err := st.s.ready(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := st.s.db.Reads().Query(ctx, `SELECT name FROM sealed WHERE substr(name, 1, ?) = ? ORDER BY name`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	var name string
	for rows.Next(&name) {
		out = append(out, name)
	}
	return out, rows.Err()
}

// write is a write made here when this node leads cm's database, and by the node
// that does otherwise.
func (st sealed) write(ctx context.Context, here func() error, there func(cmv1connect.SealedServiceClient) error) error {
	conn, err := st.s.leader(nil)
	if err != nil {
		return err
	}
	if conn == nil {
		return here()
	}
	defer conn.Close()
	return there(cmv1connect.NewSealedServiceClient(conn.HTTP(), conn.URL(), codec.Option()))
}

func (st sealed) put(ctx context.Context, name string, v *keyringv1.Sealed) error {
	return st.s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		_, err := tx.Exec(ctx, `INSERT INTO sealed (name, owner, key, version, copy, ring, nonce, ciphertext, genesis_r, genesis_key) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (name) DO UPDATE SET owner = excluded.owner, key = excluded.key, version = excluded.version, copy = excluded.copy, ring = excluded.ring,
			nonce = excluded.nonce, ciphertext = excluded.ciphertext, genesis_r = excluded.genesis_r, genesis_key = excluded.genesis_key`,
			name, v.GetKey().GetOwner(), strings.Join(v.GetKey().GetName(), "/"), int64(v.GetVersion()), v.GetCopy(), v.GetRing(),
			v.GetNonce(), v.GetCiphertext(), v.GetGenesisR(), v.GetGenesisKey())
		return nil, err
	})
}

// replace writes v while the secret still holds was, read and written in one
// commit, so a value set meanwhile is never written over.
func (st sealed) replace(ctx context.Context, name string, was, v *keyringv1.Sealed) error {
	return st.s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		have, err := read(ctx, tx, name)
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, keyring.ErrChanged
		}
		if err != nil {
			return nil, err
		}
		if !proto.Equal(have, was) {
			return nil, keyring.ErrChanged
		}
		_, err = tx.Exec(ctx, `UPDATE sealed SET owner = ?, key = ?, version = ?, copy = ?, ring = ?, nonce = ?, ciphertext = ?, genesis_r = ?, genesis_key = ? WHERE name = ?`,
			v.GetKey().GetOwner(), strings.Join(v.GetKey().GetName(), "/"), int64(v.GetVersion()), v.GetCopy(), v.GetRing(),
			v.GetNonce(), v.GetCiphertext(), v.GetGenesisR(), v.GetGenesisKey(), name)
		return nil, err
	})
}

func (st sealed) delete(ctx context.Context, name string) error {
	return st.s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		_, err := tx.Exec(ctx, `DELETE FROM sealed WHERE name = ?`, name)
		return nil, err
	})
}

// sealedHandler is SealedService: the writes another cm node hands this one, which
// leads cm's database.
type sealedHandler struct{ s *Store }

var _ cmv1connect.SealedServiceHandler = sealedHandler{}

func (h sealedHandler) Put(ctx context.Context, req *connect.Request[cmv1.SealedPut]) (*connect.Response[cmv1.Empty], error) {
	return answered(sealed{h.s}.put(ctx, req.Msg.GetName(), req.Msg.GetSealed()))
}

func (h sealedHandler) Replace(ctx context.Context, req *connect.Request[cmv1.SealedReplace]) (*connect.Response[cmv1.Empty], error) {
	return answered(sealed{h.s}.replace(ctx, req.Msg.GetName(), req.Msg.GetOld(), req.Msg.GetSealed()))
}

func (h sealedHandler) Delete(ctx context.Context, req *connect.Request[cmv1.SealedName]) (*connect.Response[cmv1.Empty], error) {
	return answered(sealed{h.s}.delete(ctx, req.Msg.GetName()))
}

func answered(err error) (*connect.Response[cmv1.Empty], error) {
	switch {
	case err == nil:
		return connect.NewResponse(&cmv1.Empty{}), nil
	case errors.Is(err, keyring.ErrChanged):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return nil, connect.NewError(connect.CodeUnavailable, err)
}
