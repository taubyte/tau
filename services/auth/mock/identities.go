package mock

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// Identities is who auth says a token belongs to: the tokens a test issued, each to
// its user.
type Identities struct {
	mu    sync.Mutex
	users map[string]string
	err   error
	asked int
}

// NewIdentities is identities that know no token.
func NewIdentities() *Identities { return &Identities{users: map[string]string{}} }

// Issue has token verify as user's from now on.
func (i *Identities) Issue(token, user string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.users[token] = user
}

// Fail makes every verification err, as an auth no node answers for; nil verifies
// again.
func (i *Identities) Fail(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.err = err
}

// Asked is how many tokens were verified.
func (i *Identities) Asked() int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.asked
}

// errUnknown is a token auth issued to nobody.
var errUnknown = errors.New("mock: no user holds that token")

// identityService is i answering IdentityService as auth does: a token it issued
// names its user, any other is unauthenticated.
type identityService struct {
	authv1connect.UnimplementedIdentityServiceHandler
	i *Identities
}

func (s identityService) Verify(_ context.Context, req *connect.Request[authv1.VerifyRequest]) (*connect.Response[authv1.Principal], error) {
	s.i.mu.Lock()
	defer s.i.mu.Unlock()
	s.i.asked++
	if s.i.err != nil {
		return nil, wired(s.i.err)
	}
	user, ok := s.i.users[req.Msg.GetToken()]
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errUnknown)
	}
	return connect.NewResponse(&authv1.Principal{User: &authv1.User{Id: user}}), nil
}
