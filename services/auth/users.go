package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"connectrpc.com/connect"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/services/auth/password"
	"github.com/taubyte/tau/services/secrets"
)

// AdminID is the built-in admin's user id. It is fixed, so every node names
// the admin alike without anything having been written.
const AdminID = "admin"

// Roles and capabilities as stored.
const (
	roleAdmin  = "admin"
	roleMember = "member"
	capLogin   = "login"
	capAPIKey  = "apikey"
)

// user is an account. Name is its username, unique in the cloud and never
// changing (D84); Caps say what it may do: sign in with its password, hold API
// tokens.
type user struct {
	ID       string
	Name     string
	Email    string
	Role     string
	Disabled bool
	Caps     []string
	Builtin  bool
	Created  int64
}

func (u user) can(c string) bool {
	if u.Builtin {
		return c == capLogin
	}
	return slices.Contains(u.Caps, c)
}

func newID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// validName is a local user's name: what they type to sign in.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func (s *Service) admin() (user, bool) {
	a := s.cfg.Admin
	if a.Name == "" {
		return user{}, false
	}
	return user{ID: AdminID, Name: strings.ToLower(a.Name), Role: roleAdmin, Disabled: a.Disabled, Builtin: true}, true
}

// user loads one user.
func (s *Service) user(ctx context.Context, id string) (user, error) {
	if a, ok := s.admin(); ok && id == AdminID {
		return a, nil
	}
	return s.userWhere(ctx, s.tables, `id = ?`, id)
}

// active is a user who may act: present and not disabled.
func (s *Service) active(ctx context.Context, id string) (user, error) {
	u, err := s.user(ctx, id)
	if err != nil {
		return user{}, err
	}
	if u.Disabled {
		return user{}, ErrNotFound
	}
	return u, nil
}

// byName is the user, or the admin, whose username is name.
func (s *Service) byName(ctx context.Context, name string) (user, error) {
	name = strings.ToLower(name)
	if a, ok := s.admin(); ok && a.Name == name {
		return a, nil
	}
	if !validName.MatchString(name) {
		return user{}, ErrNotFound
	}
	return s.userWhere(ctx, s.tables, `username = ?`, name)
}

func (s *Service) hash(ctx context.Context) (func(), error) {
	select {
	case s.hashing <- struct{}{}:
		return func() { <-s.hashing }, nil
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeResourceExhausted, ctx.Err())
	}
}

func (s *Service) checkPassword(ctx context.Context, u user, pw string) error {
	var h password.Hash
	var pepper []byte
	if u.Builtin {
		phc, err := s.keys.vault.Get(ctx, AdminSecret)
		if errors.Is(err, secrets.ErrNotSet) {
			s.logs().Warnf("admin login refused: the admin password has not been initialized in the secrets service (secret %q is not set)", AdminSecret)
			return connect.NewError(connect.CodeNotFound, fmt.Errorf("auth: the admin has no password in the secrets service yet: %w", err))
		}
		if err != nil {
			s.logs().Errorf("admin login refused: reading secret %q from the secrets service: %s", AdminSecret, err)
			return connect.NewError(connect.CodeUnavailable, fmt.Errorf("auth: the admin cannot sign in until the secrets service answers: %w", err))
		}
		if h, err = password.Parse(string(phc)); err != nil {
			s.logs().Errorf("admin login refused: secret %q in the secrets service is not a password hash; it is corrupted and must be reset", AdminSecret)
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("auth: the admin's password in the secrets service is not a hash: %w", err))
		}
	} else {
		var err error
		if h, err = s.passwordOf(ctx, u.ID); err != nil {
			return err
		}
		if h.Pepper != "" {
			p, err := s.keys.PepperNamed(ctx, h.Pepper)
			if errors.Is(err, secrets.ErrUnknownVersion) {
				return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("auth: this password was hashed under a pepper the cloud no longer holds, so it must be set again: %w", err))
			}
			if err != nil {
				return connect.NewError(connect.CodeUnavailable, err)
			}
			pepper = p
		}
	}
	release, err := s.hash(ctx)
	if err != nil {
		return err
	}
	defer release()
	return h.Verify(pw, pepper)
}

func (s *Service) toProto(ctx context.Context, u user) (*authv2.User, error) {
	p := &authv2.User{Id: u.ID, Name: u.Name, Email: u.Email, Disabled: u.Disabled, Builtin: u.Builtin, CreatedUnix: u.Created / 1e9}
	p.Role = authv2.Role_ROLE_MEMBER
	if u.Role == roleAdmin {
		p.Role = authv2.Role_ROLE_ADMIN
	}
	for _, c := range u.Caps {
		switch c {
		case capLogin:
			p.Capabilities = append(p.Capabilities, authv2.Capability_CAPABILITY_LOGIN)
		case capAPIKey:
			p.Capabilities = append(p.Capabilities, authv2.Capability_CAPABILITY_APIKEY)
		}
	}
	if !u.Builtin {
		links, err := s.links(ctx, u.ID)
		if err != nil {
			return nil, err
		}
		p.Links = links
	}
	return p, nil
}
