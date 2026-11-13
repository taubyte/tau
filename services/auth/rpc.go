package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/oauth2"

	"github.com/taubyte/tau/pkg/proto/codec"
	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2/authv2connect"
	"github.com/taubyte/tau/services/auth/password"
	"github.com/taubyte/tau/services/auth/projects"
)

func (s *Service) mount() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(authv2connect.NewIdentityServiceHandler(&identityHandler{s}, codec.Option()))
	mux.Handle(authv2connect.NewSessionServiceHandler(&sessionHandler{s}, codec.Option()))
	mux.Handle(authv2connect.NewUserServiceHandler(&userHandler{s}, codec.Option()))
	mux.Handle(authv2connect.NewGitTokenServiceHandler(gitTokenHandler{s}, codec.Option()))
	mux.Handle(authv2connect.NewForgeTokenServiceHandler(forgeTokenHandler{s}, codec.Option()))
	if s.projects != nil {
		projects.Serve(mux, s.projects)
	}
	if s.orgServer != nil {
		s.orgServer.Mount(mux)
		s.orgServer.MountLinks(mux)
		s.db.sync.Mount(mux)
	}
	return mux
}

func (s *Service) caller(ctx context.Context, h http.Header) (principal, error) {
	raw, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	if !ok || raw == "" {
		return principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("auth: no tau token"))
	}
	return s.verify(ctx, raw)
}

// signedIn is the caller when the request carries a tau token, and nil when
// it carries none. A token that does not verify is refused rather than
// ignored: a caller connecting a forge must not be signed in as whoever the
// forge says instead.
func (s *Service) signedIn(ctx context.Context, h http.Header) (*principal, error) {
	if h.Get("Authorization") == "" {
		return nil, nil
	}
	p, err := s.caller(ctx, h)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

type sessionHandler struct{ s *Service }

func (h *sessionHandler) Providers(ctx context.Context, _ *connect.Request[authv2.ProvidersRequest]) (*connect.Response[authv2.ProvidersResponse], error) {
	return connect.NewResponse(&authv2.ProvidersResponse{Providers: h.s.providerList(), Password: true}), nil
}

// errLogin is every password refusal: which half was wrong is not said.
var errLogin = connect.NewError(connect.CodeUnauthenticated, errors.New("auth: the name or the password is wrong"))

func (h *sessionHandler) Login(ctx context.Context, req *connect.Request[authv2.LoginRequest]) (*connect.Response[authv2.SignedIn], error) {
	u, err := h.s.byName(ctx, req.Msg.GetName())
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, errLogin
	case err != nil:
		return nil, connect.NewError(connect.CodeUnavailable, err)
	case u.Disabled || !u.can(capLogin):
		return nil, errLogin
	}
	if err := h.s.checkPassword(ctx, u, req.Msg.GetPassword()); err != nil {
		var ce *connect.Error
		if errors.As(err, &ce) {
			return nil, err
		}
		return nil, errLogin
	}
	sess, err := h.s.issue(ctx, u)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.SignedIn{Session: sess}), nil
}

// SignUp makes an account and signs it in (D83, D84).
func (h *sessionHandler) SignUp(ctx context.Context, req *connect.Request[authv2.SignUpRequest]) (*connect.Response[authv2.SignedIn], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewSessionServiceClient, authv2connect.SessionServiceClient.SignUp); sent {
		return res, err
	}
	u, err := h.s.signUp(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	sess, err := h.s.issue(ctx, u)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.SignedIn{Session: sess}), nil
}

func (h *sessionHandler) Refresh(ctx context.Context, req *connect.Request[authv2.RefreshRequest]) (*connect.Response[authv2.SignedIn], error) {
	sess, err := h.s.refresh(ctx, req.Msg.GetRefreshToken())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.SignedIn{Session: sess}), nil
}

func (h *sessionHandler) Logout(ctx context.Context, req *connect.Request[authv2.LogoutRequest]) (*connect.Response[authv2.LogoutResponse], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewSessionServiceClient, authv2connect.SessionServiceClient.Logout); sent {
		return res, err
	}
	// The access token the call carries is revoked too, when it has one.
	if p, err := h.s.caller(ctx, req.Header()); err == nil && !p.apiKey {
		if err := h.s.revoke(ctx, revokedAccess, p.tokenID, p.expires); err != nil {
			return nil, err
		}
		if p.session != "" {
			if err := h.s.revoke(ctx, revokedSession, p.session, h.s.now().Add(h.s.cfg.RefreshTTL).UnixNano()); err != nil {
				return nil, err
			}
		}
	}
	if err := h.s.logout(ctx, req.Msg.GetRefreshToken()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.LogoutResponse{}), nil
}

func (h *sessionHandler) Authorize(ctx context.Context, req *connect.Request[authv2.AuthorizeRequest]) (*connect.Response[authv2.AuthorizeResponse], error) {
	resp, err := h.s.authorize(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

// connecting reports whether a forge sign-in is made by a signed-in caller, which
// links the forge account to them: a write.
func connecting(h http.Header) bool { return h.Get("Authorization") != "" }

func (h *sessionHandler) Exchange(ctx context.Context, req *connect.Request[authv2.ExchangeRequest]) (*connect.Response[authv2.SignedIn], error) {
	if connecting(req.Header()) {
		if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewSessionServiceClient, authv2connect.SessionServiceClient.Exchange); sent {
			return res, err
		}
	}
	as, err := h.s.signedIn(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	resp, err := h.s.exchange(ctx, as, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (h *sessionHandler) DeviceStart(ctx context.Context, req *connect.Request[authv2.DeviceStartRequest]) (*connect.Response[authv2.DeviceStartResponse], error) {
	resp, err := h.s.deviceStart(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (h *sessionHandler) DevicePoll(ctx context.Context, req *connect.Request[authv2.DevicePollRequest]) (*connect.Response[authv2.DevicePollResponse], error) {
	if connecting(req.Header()) {
		if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewSessionServiceClient, authv2connect.SessionServiceClient.DevicePoll); sent {
			return res, err
		}
	}
	as, err := h.s.signedIn(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	resp, err := h.s.devicePoll(ctx, as, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(resp), nil
}

func (h *sessionHandler) Pasted(ctx context.Context, req *connect.Request[authv2.PastedRequest]) (*connect.Response[authv2.SignedIn], error) {
	if req.Msg.GetToken() == "" {
		return nil, invalid("no token")
	}
	if connecting(req.Header()) {
		if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewSessionServiceClient, authv2connect.SessionServiceClient.Pasted); sent {
			return res, err
		}
	}
	as, err := h.s.signedIn(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	signed, err := h.s.signInForge(ctx, as, req.Msg.GetProvider(), &oauth2.Token{AccessToken: req.Msg.GetToken()}, req.Msg.GetUsername())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(signed), nil
}

func (h *sessionHandler) Renew(ctx context.Context, req *connect.Request[authv2.RenewRequest]) (*connect.Response[authv2.ForgeToken], error) {
	if _, err := h.s.caller(ctx, req.Header()); err != nil {
		return nil, err
	}
	ft, err := h.s.renew(ctx, req.Msg.GetHost(), req.Msg.GetRefreshToken())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(ft), nil
}

func (h *sessionHandler) Whoami(ctx context.Context, req *connect.Request[authv2.WhoamiRequest]) (*connect.Response[authv2.User], error) {
	p, err := h.s.caller(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	u, err := h.s.toProto(ctx, p.user)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(u), nil
}

type userHandler struct{ s *Service }

// as is the caller; admin says they must be an admin.
func (h *userHandler) as(ctx context.Context, hd http.Header, admin bool) (user, error) {
	p, err := h.s.caller(ctx, hd)
	if err != nil {
		return user{}, err
	}
	if admin && p.user.Role != roleAdmin {
		return user{}, connect.NewError(connect.CodePermissionDenied, errors.New("auth: that is an admin's to do"))
	}
	return p.user, nil
}

func (h *userHandler) target(ctx context.Context, id string) (user, error) {
	u, err := h.s.user(ctx, id)
	switch {
	case errors.Is(err, ErrNotFound):
		return user{}, connect.NewError(connect.CodeNotFound, errors.New("auth: no such user"))
	case err != nil:
		return user{}, connect.NewError(connect.CodeUnavailable, err)
	}
	return u, nil
}

var errBuiltin = connect.NewError(connect.CodeFailedPrecondition, errors.New("auth: the built-in admin is configured, not managed"))

func (h *userHandler) reply(ctx context.Context, id string) (*connect.Response[authv2.User], error) {
	u, err := h.target(ctx, id)
	if err != nil {
		return nil, err
	}
	p, err := h.s.toProto(ctx, u)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(p), nil
}

func (h *userHandler) ListUsers(ctx context.Context, req *connect.Request[authv2.ListUsersRequest]) (*connect.Response[authv2.ListUsersResponse], error) {
	if _, err := h.as(ctx, req.Header(), true); err != nil {
		return nil, err
	}
	us, err := h.s.list(ctx)
	if err != nil {
		return nil, err
	}
	out := &authv2.ListUsersResponse{}
	for _, u := range us {
		p, err := h.s.toProto(ctx, u)
		if err != nil {
			return nil, err
		}
		out.Users = append(out.Users, p)
	}
	return connect.NewResponse(out), nil
}

func role(r authv2.Role) string {
	if r == authv2.Role_ROLE_ADMIN {
		return roleAdmin
	}
	return roleMember
}

func (h *userHandler) CreateUser(ctx context.Context, req *connect.Request[authv2.CreateUserRequest]) (*connect.Response[authv2.User], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.CreateUser); sent {
		return res, err
	}
	if _, err := h.as(ctx, req.Header(), true); err != nil {
		return nil, err
	}
	m := req.Msg
	var caps []string
	for _, c := range m.GetCapabilities() {
		switch c {
		case authv2.Capability_CAPABILITY_LOGIN:
			caps = append(caps, capLogin)
		case authv2.Capability_CAPABILITY_APIKEY:
			caps = append(caps, capAPIKey)
		default:
			return nil, invalid("unknown capability %v", c)
		}
	}
	if len(caps) == 0 {
		return nil, invalid("a local user needs the login or the apikey capability")
	}
	login := slices.Contains(caps, capLogin)
	if login {
		if err := password.Check(m.GetPassword()); err != nil {
			return nil, invalid("%v", err)
		}
	} else if m.GetPassword() != "" {
		return nil, invalid("a user without the login capability has no password")
	}
	u, err := h.s.create(ctx, newUser{Name: m.GetName(), Email: m.GetEmail(), Role: role(m.GetRole()), Caps: caps, Password: m.GetPassword()})
	if err != nil {
		return nil, err
	}
	return h.reply(ctx, u.ID)
}

func (h *userHandler) DeleteUser(ctx context.Context, req *connect.Request[authv2.UserRequest]) (*connect.Response[authv2.Empty], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.DeleteUser); sent {
		return res, err
	}
	if _, err := h.as(ctx, req.Header(), true); err != nil {
		return nil, err
	}
	u, err := h.target(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if u.Builtin {
		return nil, errBuiltin
	}
	if err := h.s.remove(ctx, u); err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.Empty{}), nil
}

func (h *userHandler) SetRole(ctx context.Context, req *connect.Request[authv2.SetRoleRequest]) (*connect.Response[authv2.User], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.SetRole); sent {
		return res, err
	}
	if _, err := h.as(ctx, req.Header(), true); err != nil {
		return nil, err
	}
	u, err := h.target(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if u.Builtin {
		return nil, errBuiltin
	}
	if err := h.s.setField(ctx, u.ID, "role", role(req.Msg.GetRole())); err != nil {
		return nil, err
	}
	return h.reply(ctx, u.ID)
}

func (h *userHandler) SetDisabled(ctx context.Context, req *connect.Request[authv2.SetDisabledRequest]) (*connect.Response[authv2.User], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.SetDisabled); sent {
		return res, err
	}
	if _, err := h.as(ctx, req.Header(), true); err != nil {
		return nil, err
	}
	u, err := h.target(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	if u.Builtin {
		return nil, errBuiltin
	}
	if err := h.s.setField(ctx, u.ID, "disabled", req.Msg.GetDisabled()); err != nil {
		return nil, err
	}
	return h.reply(ctx, u.ID)
}

func (h *userHandler) SetPassword(ctx context.Context, req *connect.Request[authv2.SetPasswordRequest]) (*connect.Response[authv2.Empty], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.SetPassword); sent {
		return res, err
	}
	id := req.Msg.GetId()
	me, err := h.as(ctx, req.Header(), id != "")
	if err != nil {
		return nil, err
	}
	if id == "" {
		id = me.ID
	}
	u, err := h.target(ctx, id)
	if err != nil {
		return nil, err
	}
	if u.Builtin {
		return nil, errBuiltin
	}
	if !u.can(capLogin) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("auth: that user may not sign in with a password"))
	}
	if err := h.s.setPassword(ctx, u.ID, req.Msg.GetPassword()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.Empty{}), nil
}

func (h *userHandler) CreateInvite(ctx context.Context, req *connect.Request[authv2.CreateInviteRequest]) (*connect.Response[authv2.Invite], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.CreateInvite); sent {
		return res, err
	}
	me, err := h.as(ctx, req.Header(), true)
	if err != nil {
		return nil, err
	}
	inv, err := h.s.createInvite(ctx, me, role(req.Msg.GetRole()), time.Duration(req.Msg.GetTtlSeconds())*time.Second, req.Msg.GetNote())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(inv), nil
}

func (h *userHandler) ListInvites(ctx context.Context, req *connect.Request[authv2.Empty]) (*connect.Response[authv2.ListInvitesResponse], error) {
	if _, err := h.as(ctx, req.Header(), true); err != nil {
		return nil, err
	}
	invs, err := h.s.listInvites(ctx)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.ListInvitesResponse{Invites: invs}), nil
}

func (h *userHandler) DeleteInvite(ctx context.Context, req *connect.Request[authv2.UserRequest]) (*connect.Response[authv2.Empty], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.DeleteInvite); sent {
		return res, err
	}
	if _, err := h.as(ctx, req.Header(), true); err != nil {
		return nil, err
	}
	if err := h.s.deleteInvite(ctx, req.Msg.GetId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.Empty{}), nil
}

func (h *userHandler) CreateToken(ctx context.Context, req *connect.Request[authv2.CreateTokenRequest]) (*connect.Response[authv2.Token], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.CreateToken); sent {
		return res, err
	}
	forUser := req.Msg.GetUser()
	me, err := h.as(ctx, req.Header(), forUser != "")
	if err != nil {
		return nil, err
	}
	u := me
	if forUser != "" {
		if u, err = h.target(ctx, forUser); err != nil {
			return nil, err
		}
	}
	t, err := h.s.createAPIKey(ctx, u, req.Msg.GetName(), time.Duration(req.Msg.GetTtlSeconds())*time.Second)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(t), nil
}

func (h *userHandler) ListTokens(ctx context.Context, req *connect.Request[authv2.ListTokensRequest]) (*connect.Response[authv2.ListTokensResponse], error) {
	of := req.Msg.GetUser()
	me, err := h.as(ctx, req.Header(), false)
	if err != nil {
		return nil, err
	}
	if of == "" {
		of = me.ID
	} else if of != me.ID && me.Role != roleAdmin {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("auth: that is an admin's to do"))
	}
	ts, err := h.s.listAPIKeys(ctx, of)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.ListTokensResponse{Tokens: ts}), nil
}

func (h *userHandler) RevokeToken(ctx context.Context, req *connect.Request[authv2.RevokeTokenRequest]) (*connect.Response[authv2.Empty], error) {
	if res, sent, err := onLeader(ctx, h.s, req, authv2connect.NewUserServiceClient, authv2connect.UserServiceClient.RevokeToken); sent {
		return res, err
	}
	me, err := h.as(ctx, req.Header(), false)
	if err != nil {
		return nil, err
	}
	if err := h.s.revokeAPIKey(ctx, me, req.Msg.GetId()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&authv2.Empty{}), nil
}
