package mock

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/services/auth/client"
	"github.com/taubyte/tau/services/auth/orgs"
)

// LinksNode is the links l keeps as a service of one node: once started, they answer
// on auth's protocol, as LinkService answers the cloud's own services, and so do the
// identities it verifies with, if any.
type LinksNode struct {
	*Links
	h          service.Host
	identities *Identities
	listener   *rpc.Server
}

var _ service.Service = (*LinksNode)(nil)

// On is l made on the node h is, in auth's place.
func (l *Links) On(h service.Host) *LinksNode { return &LinksNode{Links: l, h: h} }

// Verifying is n verifying tokens with i too, as auth's IdentityService.
func (n *LinksNode) Verifying(i *Identities) *LinksNode {
	n.identities = i
	return n
}

func (n *LinksNode) Descriptor() service.Descriptor { return service.Descriptor{Name: service.Auth} }

func (n *LinksNode) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.Handle(authv1connect.NewLinkServiceHandler(linkService{n.Links}, codec.Option()))
	if n.identities != nil {
		mux.Handle(authv1connect.NewIdentityServiceHandler(identityService{i: n.identities}, codec.Option()))
	}
	listener, err := rpc.Listen(ctx, n.h.Peer().Host(), client.Protocol, mux)
	if err != nil {
		return err
	}
	n.listener = listener
	n.h.Serve(client.Protocol, n)
	return nil
}

func (n *LinksNode) Close() error {
	if n.listener != nil {
		return n.listener.Close()
	}
	return nil
}

// linkService is l answering LinkService.
type linkService struct{ l *Links }

var _ authv1connect.LinkServiceHandler = linkService{}

// wired is err as auth's LinkService answers it: a link, a role or credentials there
// are none of is NotFound, and anything else is internal.
func wired(err error) error {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	if errors.Is(err, orgs.ErrNoCredentials) || errors.Is(err, orgs.ErrNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func (s linkService) Links(ctx context.Context, req *connect.Request[authv1.LinksRequest]) (*connect.Response[authv1.ListLinksResponse], error) {
	ls, err := s.l.Linked(ctx, req.Msg.GetProject(), req.Msg.GetRepository())
	if err != nil {
		return nil, wired(err)
	}
	return connect.NewResponse(&authv1.ListLinksResponse{Links: ls}), nil
}

func (s linkService) Role(ctx context.Context, req *connect.Request[authv1.LinkRoleRequest]) (*connect.Response[authv1.LinkRoleAnswer], error) {
	r, err := s.l.Role(ctx, req.Msg.GetProject(), req.Msg.GetUser())
	if err != nil {
		return nil, wired(err)
	}
	return connect.NewResponse(&authv1.LinkRoleAnswer{Role: authv1.OrgRole(r)}), nil
}

func (s linkService) Named(ctx context.Context, req *connect.Request[authv1.NamedRequest]) (*connect.Response[authv1.ProjectNames], error) {
	org, name, err := s.l.Named(ctx, req.Msg.GetProject())
	if err != nil {
		return nil, wired(err)
	}
	return connect.NewResponse(&authv1.ProjectNames{Org: org, Project: name}), nil
}

func (s linkService) Projects(context.Context, *connect.Request[authv1.AllProjectsRequest]) (*connect.Response[authv1.ListOrgProjectsResponse], error) {
	ps, err := s.l.Projects()
	if err != nil {
		return nil, wired(err)
	}
	return connect.NewResponse(&authv1.ListOrgProjectsResponse{Projects: ps}), nil
}

func (s linkService) Prove(ctx context.Context, req *connect.Request[authv1.ProveLinkRequest]) (*connect.Response[authv1.RepositoryLink], error) {
	m := req.Msg
	var err error
	if c := m.GetCredentials(); c != "" {
		err = s.l.ProveRelink(ctx, m.GetProject(), m.GetRepository(), c)
	} else {
		err = s.l.Prove(ctx, m.GetProject(), m.GetRepository())
	}
	if err != nil {
		return nil, wired(err)
	}
	return s.link(ctx, m.GetProject(), m.GetRepository())
}

func (s linkService) KeyRead(ctx context.Context, req *connect.Request[authv1.KeyReadRequest]) (*connect.Response[authv1.RepositoryLink], error) {
	if err := s.l.KeyRead(ctx, req.Msg.GetProject(), req.Msg.GetRepository(), req.Msg.GetRefused()); err != nil {
		return nil, wired(err)
	}
	return s.link(ctx, req.Msg.GetProject(), req.Msg.GetRepository())
}

func (s linkService) link(ctx context.Context, project, repository string) (*connect.Response[authv1.RepositoryLink], error) {
	ls, err := s.l.Linked(ctx, project, repository)
	if err != nil {
		return nil, wired(err)
	}
	if len(ls) == 0 {
		return nil, wired(orgs.ErrNotFound)
	}
	return connect.NewResponse(ls[0]), nil
}

func (s linkService) HookSecret(ctx context.Context, req *connect.Request[authv1.CredentialsRequest]) (*connect.Response[authv1.LinkHookSecret], error) {
	m := req.Msg
	var (
		rec *authv1.LinkHookSecret
		err error
	)
	if c := m.GetCredentials(); c != "" {
		rec, err = s.l.RelinkHookSecret(ctx, m.GetProject(), m.GetRepository(), c)
	} else {
		rec, err = s.l.HookSecret(ctx, m.GetProject(), m.GetRepository())
	}
	if err != nil {
		return nil, wired(err)
	}
	return connect.NewResponse(rec), nil
}

func (s linkService) DeployKey(ctx context.Context, req *connect.Request[authv1.CredentialsRequest]) (*connect.Response[authv1.LinkDeployKey], error) {
	m := req.Msg
	var (
		k   string
		err error
	)
	if c := m.GetCredentials(); c != "" {
		k, err = s.l.RelinkDeployKey(ctx, m.GetProject(), m.GetRepository(), c)
	} else {
		k, err = s.l.DeployKey(ctx, m.GetProject(), m.GetRepository())
	}
	if err != nil {
		return nil, wired(err)
	}
	return connect.NewResponse(&authv1.LinkDeployKey{Key: k}), nil
}
