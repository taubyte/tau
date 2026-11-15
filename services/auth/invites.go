package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"github.com/samyfodil/musql/boost"

	"connectrpc.com/connect"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
)

// invites.go is how someone gets an account on an invite-only cloud.
//
// AN INVITE IS A BEARER CODE FOR A ROLE, kept by the digest of the code, and it is
// not bound to an email: an address no one has confirmed yet (D104) says where to
// write, not who someone is. Sign-up redeems it in the transaction that makes the
// account, on the one node that writes auth's database, so a code makes one
// account. An admin who hands out a code deletes it once it is not wanted.

const inviteCodePrefix = "taui_"

func (s *Service) createInvite(ctx context.Context, by user, role string, ttl time.Duration, note string) (*authv1.Invite, error) {
	if ttl <= 0 {
		ttl = s.cfg.InviteTTL
	}
	if len(note) > 256 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("auth: a note is at most 256 bytes"))
	}
	code := inviteCodePrefix + randomToken()
	now := s.now()
	inv := invite{id: digest(code)[:apiKeyIDLen], role: role, note: note, by: by.ID, expires: now.Add(ttl).UnixNano()}
	if err := s.tables.Write(ctx, func(tx *boost.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO invites (id, role, note, created_by, created, expires, redeemed_by) VALUES (?, ?, ?, ?, ?, ?, '')`,
			inv.id, inv.role, inv.note, inv.by, now.UnixNano(), inv.expires)
		return err
	}); err != nil {
		return nil, err
	}
	p := inv.proto()
	p.Code = code
	return p, nil
}

type invite struct {
	id, role, note, by string
	expires            int64
}

func (inv invite) proto() *authv1.Invite {
	p := &authv1.Invite{Id: inv.id, Role: authv1.Role_ROLE_MEMBER, ExpiresUnix: inv.expires / 1e9, Note: inv.note, CreatedBy: inv.by}
	if inv.role == roleAdmin {
		p.Role = authv1.Role_ROLE_ADMIN
	}
	return p
}

// redeem spends the invite code names within tx, which makes the account it is
// for, and is the role it gives. A code that is unknown, expired or spent is
// ErrNotFound.
func (s *Service) redeem(ctx context.Context, tx *boost.Tx, code, userID string) (string, error) {
	if code == "" {
		return "", ErrNotFound
	}
	id := digest(code)[:apiKeyIDLen]
	var role string
	err := tx.QueryRow(ctx, `SELECT role FROM invites WHERE id = ? AND redeemed_by = '' AND expires > ?`, id, s.now().UnixNano()).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `UPDATE invites SET redeemed_by = ? WHERE id = ?`, userID, id)
	return role, err
}

func (s *Service) listInvites(ctx context.Context) ([]*authv1.Invite, error) {
	if ok, err := s.made(ctx); err != nil || !ok {
		return nil, err
	}
	rows, err := s.tables.Query(ctx, `SELECT id, role, note, created_by, expires FROM invites ORDER BY created, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*authv1.Invite
	for rows.Next() {
		var inv invite
		if err := rows.Scan(&inv.id, &inv.role, &inv.note, &inv.by, &inv.expires); err != nil {
			return nil, err
		}
		out = append(out, inv.proto())
	}
	return out, rows.Err()
}

func (s *Service) deleteInvite(ctx context.Context, id string) error {
	return s.tables.Write(ctx, func(tx *boost.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM invites WHERE id = ?`, id)
		return err
	})
}

// digest is a fixed-width stand-in for an invite's code, which is secret.
func digest(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}
