package orgs

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/samyfodil/musql/replication"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
)

// Callers is who a request comes from: auth verifies the tau token it carries.
type Callers interface {
	Caller(ctx context.Context, h http.Header) (string, error)
}

// Server serves OrgService. A write reaching a node that does not lead the orgs
// database is sent to the one that does, once.
type Server struct {
	orgs    *Orgs
	callers Callers

	// leading is the database orgs are kept in as a write reaches the node leading
	// it. Without a group, this node writes.
	leading raftsql.Leading
}

func NewServer(o *Orgs, callers Callers, leading raftsql.Leading) *Server {
	return &Server{orgs: o, callers: callers, leading: leading}
}

// Mount serves OrgService on mux.
func (s *Server) Mount(mux *http.ServeMux) {
	mux.Handle(authv1connect.NewOrgServiceHandler(handler{s}, codec.Option()))
}

// MountLinks serves LinkService on mux, auth's p2p one: the cloud's own services
// read links and their credentials there.
func (s *Server) MountLinks(mux *http.ServeMux) {
	mux.Handle(authv1connect.NewLinkServiceHandler(linkHandler{s}, codec.Option()))
}

// Links is LinkService as a client on this node calls it, with no stream.
func (s *Server) Links() authv1connect.LinkServiceClient { return linkHandler{s} }

// Orgs is the database this node serves.
func (s *Server) Orgs() *Orgs { return s.orgs }

// leader is a client of the node leading the orgs database, when that is another.
func (s *Server) leader(h http.Header) (authv1connect.OrgServiceClient, *rpc.Client, error) {
	conn, err := s.leaderConn(h)
	if conn == nil || err != nil {
		return nil, nil, err
	}
	return authv1connect.NewOrgServiceClient(conn.HTTP(), conn.URL(), codec.Option()), conn, nil
}

// Leads reports whether this node writes the orgs database itself.
func (s *Server) Leads() bool { return s.leading.Group == nil || s.leading.Group.IsLeader() }

// leaderConn is a connection to the node leading the orgs database, nil when this
// node leads it.
func (s *Server) leaderConn(h http.Header) (*rpc.Client, error) {
	if s.leading.Group == nil {
		return nil, nil
	}
	return s.leading.Writer(h)
}

// write makes a write here when this node leads, and on the leader otherwise.
func write[Req, Res any](
	ctx context.Context, s *Server, req *connect.Request[Req],
	remote func(authv1connect.OrgServiceClient, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
	local func(caller string) (*Res, error),
) (*connect.Response[Res], error) {
	client, conn, err := s.leader(req.Header())
	if err != nil {
		return nil, err
	}
	if client != nil {
		defer conn.Close()
		sent := raftsql.Sent(req.Msg)
		sent.Header().Set("Authorization", req.Header().Get("Authorization"))
		return remote(client, ctx, sent)
	}
	return read(ctx, s, req, local)
}

// read answers here.
func read[Req, Res any](ctx context.Context, s *Server, req *connect.Request[Req], local func(caller string) (*Res, error)) (*connect.Response[Res], error) {
	caller, err := s.callers.Caller(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	res, err := local(caller)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(res), nil
}

func wire(err error) error {
	var ce *connect.Error
	switch {
	case errors.As(err, &ce):
		return err
	case errors.Is(err, ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrTaken), errors.Is(err, ErrMember):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, ErrForbidden):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, ErrPersonal), errors.Is(err, ErrNotEmpty), errors.Is(err, ErrLastOwner), errors.Is(err, ErrLastSpace), errors.Is(err, ErrMainLinked):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case Unavailable(err):
		return connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// Unavailable is whether err is a write to send again, to whichever node writes the
// orgs database by then: the leader that has not yet applied all before it, a node
// that stopped leading mid-write or is shutting down, or a group taking no writes
// while it hands its state to another.
func Unavailable(err error) bool {
	return errors.Is(err, replication.ErrNotWriter) ||
		errors.Is(err, raft.ErrNotLeader) ||
		errors.Is(err, raft.ErrLeadershipLost) ||
		errors.Is(err, raft.ErrFrozen) ||
		errors.Is(err, raft.ErrShutdown)
}

func orgToWire(g Org) *authv1.Org {
	return &authv1.Org{Id: g.ID, Name: g.Name, Personal: g.Personal, Role: authv1.OrgRole(g.Role), CreatedUnix: g.Created / 1e9}
}

func spaceToWire(s Space) *authv1.Space {
	return &authv1.Space{Id: s.ID, Org: s.Org, Name: s.Name, Role: authv1.OrgRole(s.Role), CreatedUnix: s.Created / 1e9}
}

func memberToWire(m Member) *authv1.Membership {
	return &authv1.Membership{Org: m.Org, Space: m.Space, User: m.User, Username: m.Username, Role: authv1.OrgRole(m.Role), AddedUnix: m.Added / 1e9}
}

func invitationToWire(in Invitation) *authv1.Invitation {
	return &authv1.Invitation{
		Id: in.ID, Org: in.Org, Space: in.Space, User: in.User, Username: in.Username,
		Role: authv1.OrgRole(in.Role), InvitedBy: in.By, CreatedUnix: in.Created / 1e9,
	}
}

func linkToWire(l Link) *authv1.RepositoryLink {
	return &authv1.RepositoryLink{Project: l.Project, Repository: l.Repository, Host: l.Host, Main: l.Main, LinkedBy: l.LinkedBy, LinkedUnix: l.Linked, ProvenUnix: l.Proven, KeyRefusedUnix: l.KeyRefused, Credentials: l.Credentials, Relink: l.Relink}
}

func projectToWire(p Project) *authv1.OrgProject {
	return &authv1.OrgProject{Id: p.ID, Org: p.Org, Space: p.Space, Name: p.Name, CreatedBy: p.CreatedBy, CreatedUnix: p.Created / 1e9}
}

func wireAll[T, W any](in []T, to func(T) W) []W {
	out := make([]W, 0, len(in))
	for _, t := range in {
		out = append(out, to(t))
	}
	return out
}

type handler struct{ s *Server }

var _ authv1connect.OrgServiceHandler = handler{}

func (h handler) CreateOrg(ctx context.Context, req *connect.Request[authv1.CreateOrgRequest]) (*connect.Response[authv1.Org], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.CreateOrg, func(caller string) (*authv1.Org, error) {
		g, err := h.s.orgs.CreateOrg(ctx, caller, req.Msg.GetName())
		return orgToWire(g), err
	})
}

func (h handler) ListOrgs(ctx context.Context, req *connect.Request[authv1.ListOrgsRequest]) (*connect.Response[authv1.ListOrgsResponse], error) {
	return read(ctx, h.s, req, func(caller string) (*authv1.ListOrgsResponse, error) {
		gs, err := h.s.orgs.Orgs(ctx, caller)
		return &authv1.ListOrgsResponse{Orgs: wireAll(gs, orgToWire)}, err
	})
}

func (h handler) DeleteOrg(ctx context.Context, req *connect.Request[authv1.OrgRequest]) (*connect.Response[authv1.Empty], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.DeleteOrg, func(caller string) (*authv1.Empty, error) {
		return &authv1.Empty{}, h.s.orgs.DeleteOrg(ctx, caller, req.Msg.GetOrg())
	})
}

func (h handler) CreateSpace(ctx context.Context, req *connect.Request[authv1.CreateSpaceRequest]) (*connect.Response[authv1.Space], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.CreateSpace, func(caller string) (*authv1.Space, error) {
		sp, err := h.s.orgs.CreateSpace(ctx, caller, req.Msg.GetOrg(), req.Msg.GetName())
		return spaceToWire(sp), err
	})
}

func (h handler) ListSpaces(ctx context.Context, req *connect.Request[authv1.OrgRequest]) (*connect.Response[authv1.ListSpacesResponse], error) {
	return read(ctx, h.s, req, func(caller string) (*authv1.ListSpacesResponse, error) {
		sps, err := h.s.orgs.Spaces(ctx, caller, req.Msg.GetOrg())
		return &authv1.ListSpacesResponse{Spaces: wireAll(sps, spaceToWire)}, err
	})
}

func (h handler) DeleteSpace(ctx context.Context, req *connect.Request[authv1.SpaceRequest]) (*connect.Response[authv1.Empty], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.DeleteSpace, func(caller string) (*authv1.Empty, error) {
		return &authv1.Empty{}, h.s.orgs.DeleteSpace(ctx, caller, req.Msg.GetOrg(), req.Msg.GetSpace())
	})
}

func (h handler) ListMembers(ctx context.Context, req *connect.Request[authv1.MembersRequest]) (*connect.Response[authv1.ListMembersResponse], error) {
	return read(ctx, h.s, req, func(caller string) (*authv1.ListMembersResponse, error) {
		ms, err := h.s.orgs.Members(ctx, caller, req.Msg.GetOrg(), req.Msg.GetSpace())
		return &authv1.ListMembersResponse{Members: wireAll(ms, memberToWire)}, err
	})
}

func (h handler) SetMemberRole(ctx context.Context, req *connect.Request[authv1.SetMemberRoleRequest]) (*connect.Response[authv1.Membership], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.SetMemberRole, func(caller string) (*authv1.Membership, error) {
		m, err := h.s.orgs.SetRole(ctx, caller, req.Msg.GetOrg(), req.Msg.GetSpace(), req.Msg.GetUsername(), Role(req.Msg.GetRole()))
		return memberToWire(m), err
	})
}

func (h handler) RemoveMember(ctx context.Context, req *connect.Request[authv1.RemoveMemberRequest]) (*connect.Response[authv1.Empty], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.RemoveMember, func(caller string) (*authv1.Empty, error) {
		return &authv1.Empty{}, h.s.orgs.RemoveMember(ctx, caller, req.Msg.GetOrg(), req.Msg.GetSpace(), req.Msg.GetUsername())
	})
}

func (h handler) Invite(ctx context.Context, req *connect.Request[authv1.InviteRequest]) (*connect.Response[authv1.Invitation], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.Invite, func(caller string) (*authv1.Invitation, error) {
		in, err := h.s.orgs.Invite(ctx, caller, req.Msg.GetOrg(), req.Msg.GetSpace(), req.Msg.GetUsername(), Role(req.Msg.GetRole()))
		return invitationToWire(in), err
	})
}

func (h handler) ListInvitations(ctx context.Context, req *connect.Request[authv1.ListInvitationsRequest]) (*connect.Response[authv1.ListInvitationsResponse], error) {
	return read(ctx, h.s, req, func(caller string) (*authv1.ListInvitationsResponse, error) {
		ins, err := h.s.orgs.Invitations(ctx, caller, req.Msg.GetOrg())
		return &authv1.ListInvitationsResponse{Invitations: wireAll(ins, invitationToWire)}, err
	})
}

func (h handler) AcceptInvitation(ctx context.Context, req *connect.Request[authv1.InvitationRequest]) (*connect.Response[authv1.Membership], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.AcceptInvitation, func(caller string) (*authv1.Membership, error) {
		m, err := h.s.orgs.Accept(ctx, caller, req.Msg.GetId())
		return memberToWire(m), err
	})
}

func (h handler) DeclineInvitation(ctx context.Context, req *connect.Request[authv1.InvitationRequest]) (*connect.Response[authv1.Empty], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.DeclineInvitation, func(caller string) (*authv1.Empty, error) {
		return &authv1.Empty{}, h.s.orgs.Decline(ctx, caller, req.Msg.GetId())
	})
}

func (h handler) CreateProject(ctx context.Context, req *connect.Request[authv1.CreateProjectRequest]) (*connect.Response[authv1.OrgProject], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.CreateProject, func(caller string) (*authv1.OrgProject, error) {
		p, err := h.s.orgs.CreateProject(ctx, caller, req.Msg.GetOrg(), req.Msg.GetSpace(), req.Msg.GetName())
		return projectToWire(p), err
	})
}

func (h handler) ListProjects(ctx context.Context, req *connect.Request[authv1.ListOrgProjectsRequest]) (*connect.Response[authv1.ListOrgProjectsResponse], error) {
	return read(ctx, h.s, req, func(caller string) (*authv1.ListOrgProjectsResponse, error) {
		ps, err := h.s.orgs.Projects(ctx, caller, req.Msg.GetOrg(), req.Msg.GetSpace())
		return &authv1.ListOrgProjectsResponse{Projects: wireAll(ps, projectToWire)}, err
	})
}

func (h handler) GetProject(ctx context.Context, req *connect.Request[authv1.OrgProjectRequest]) (*connect.Response[authv1.OrgProject], error) {
	return read(ctx, h.s, req, func(caller string) (*authv1.OrgProject, error) {
		p, err := h.s.orgs.Project(ctx, caller, ProjectRef{ID: req.Msg.GetId(), Org: req.Msg.GetOrg(), Space: req.Msg.GetSpace(), Name: req.Msg.GetName()})
		return projectToWire(p), err
	})
}

func (h handler) LinkRepository(ctx context.Context, req *connect.Request[authv1.LinkRepositoryRequest]) (*connect.Response[authv1.RepositoryLink], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.LinkRepository, func(caller string) (*authv1.RepositoryLink, error) {
		m := req.Msg
		l, err := h.s.orgs.LinkRepository(ctx, caller, m.GetProject(), m.GetRepository(), m.GetHookSecret(), m.GetDeployKey())
		return linkToWire(l), err
	})
}

func (h handler) UnlinkRepository(ctx context.Context, req *connect.Request[authv1.UnlinkRepositoryRequest]) (*connect.Response[authv1.Empty], error) {
	return write(ctx, h.s, req, authv1connect.OrgServiceClient.UnlinkRepository, func(caller string) (*authv1.Empty, error) {
		return &authv1.Empty{}, h.s.orgs.UnlinkRepository(ctx, caller, req.Msg.GetProject(), req.Msg.GetRepository())
	})
}

func (h handler) ListLinks(ctx context.Context, req *connect.Request[authv1.ListLinksRequest]) (*connect.Response[authv1.ListLinksResponse], error) {
	return read(ctx, h.s, req, func(caller string) (*authv1.ListLinksResponse, error) {
		ls, err := h.s.orgs.Links(ctx, caller, req.Msg.GetProject())
		return &authv1.ListLinksResponse{Links: wireAll(ls, linkToWire)}, err
	})
}

type linkHandler struct{ s *Server }

var (
	_ authv1connect.LinkServiceHandler = linkHandler{}
	_ authv1connect.LinkServiceClient  = linkHandler{}
)

func (h linkHandler) Links(ctx context.Context, req *connect.Request[authv1.LinksRequest]) (*connect.Response[authv1.ListLinksResponse], error) {
	ls, err := h.s.orgs.LinksOf(ctx, req.Msg.GetProject(), req.Msg.GetRepository())
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&authv1.ListLinksResponse{Links: wireAll(ls, linkToWire)}), nil
}

// Role is a user's role on a project, for the cloud's own services.
func (h linkHandler) Role(ctx context.Context, req *connect.Request[authv1.LinkRoleRequest]) (*connect.Response[authv1.LinkRoleAnswer], error) {
	r, err := h.s.orgs.RoleOn(ctx, req.Msg.GetProject(), req.Msg.GetUser())
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&authv1.LinkRoleAnswer{Role: authv1.OrgRole(r)}), nil
}

// Named is a project's name and its org's, for the cloud's own services.
func (h linkHandler) Named(ctx context.Context, req *connect.Request[authv1.NamedRequest]) (*connect.Response[authv1.ProjectNames], error) {
	org, project, err := h.s.orgs.NamesOf(ctx, req.Msg.GetProject())
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&authv1.ProjectNames{Org: org, Project: project}), nil
}

// Projects is every project of every org, for the cloud's own tools.
func (h linkHandler) Projects(ctx context.Context, _ *connect.Request[authv1.AllProjectsRequest]) (*connect.Response[authv1.ListOrgProjectsResponse], error) {
	ps, err := h.s.orgs.AllProjects(ctx)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&authv1.ListOrgProjectsResponse{Projects: wireAll(ps, projectToWire)}), nil
}

// Prove marks a link proven, for forge, on the node writing the orgs database.
func (h linkHandler) Prove(ctx context.Context, req *connect.Request[authv1.ProveLinkRequest]) (*connect.Response[authv1.RepositoryLink], error) {
	conn, err := h.s.leaderConn(req.Header())
	if err != nil {
		return nil, err
	}
	if conn != nil {
		defer conn.Close()
		return authv1connect.NewLinkServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Prove(ctx, raftsql.Sent(req.Msg))
	}
	project, repository := req.Msg.GetProject(), req.Msg.GetRepository()
	if c := req.Msg.GetCredentials(); c != "" {
		err = h.s.orgs.ProveRelink(ctx, project, repository, c)
	} else {
		err = h.s.orgs.Prove(ctx, project, repository)
	}
	if err != nil {
		return nil, wire(err)
	}
	return h.link(ctx, project, repository)
}

// KeyRead records what forge found reading a link's repository with its deploy key,
// on the node writing the orgs database.
func (h linkHandler) KeyRead(ctx context.Context, req *connect.Request[authv1.KeyReadRequest]) (*connect.Response[authv1.RepositoryLink], error) {
	conn, err := h.s.leaderConn(req.Header())
	if err != nil {
		return nil, err
	}
	if conn != nil {
		defer conn.Close()
		return authv1connect.NewLinkServiceClient(conn.HTTP(), conn.URL(), codec.Option()).KeyRead(ctx, raftsql.Sent(req.Msg))
	}
	project, repository := req.Msg.GetProject(), req.Msg.GetRepository()
	if err := h.s.orgs.KeyRead(ctx, project, repository, req.Msg.GetRefused()); err != nil {
		return nil, wire(err)
	}
	return h.link(ctx, project, repository)
}

// link is one link as it now stands.
func (h linkHandler) link(ctx context.Context, project, repository string) (*connect.Response[authv1.RepositoryLink], error) {
	ls, err := h.s.orgs.LinksOf(ctx, project, repository)
	if err != nil {
		return nil, wire(err)
	}
	if len(ls) == 0 {
		return nil, wire(ErrNotFound)
	}
	return connect.NewResponse(linkToWire(ls[0])), nil
}

// HookSecret is one link's webhook secret, for forge.
func (h linkHandler) HookSecret(ctx context.Context, req *connect.Request[authv1.CredentialsRequest]) (*connect.Response[authv1.LinkHookSecret], error) {
	return credential(h.s.orgs.HookSecret(ctx, req.Msg.GetProject(), req.Msg.GetRepository(), req.Msg.GetCredentials()))
}

// DeployKey is one link's deploy key alone, for forge and a builder.
func (h linkHandler) DeployKey(ctx context.Context, req *connect.Request[authv1.CredentialsRequest]) (*connect.Response[authv1.LinkDeployKey], error) {
	return credential(h.s.orgs.DeployKey(ctx, req.Msg.GetProject(), req.Msg.GetRepository(), req.Msg.GetCredentials()))
}

// credential is one of a link's credentials as LinkService answers it: NotFound for
// a link none are kept for.
func credential[T any](rec *T, err error) (*connect.Response[T], error) {
	if errors.Is(err, ErrNoCredentials) {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(rec), nil
}
