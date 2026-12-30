package orgs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
)

// bearer takes the bearer token as the caller's user id.
type bearer struct{}

var errNoToken = connect.NewError(connect.CodeUnauthenticated, errors.New("no token"))

func (bearer) Caller(_ context.Context, h http.Header) (string, error) {
	user, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
	if !ok || user == "" {
		return "", errNoToken
	}
	return user, nil
}

const testProtocol protocol.ID = "/tau-orgs-test/v1"

func serveHTTP(t *testing.T, s *Server) authv1connect.OrgServiceClient {
	t.Helper()
	mux := http.NewServeMux()
	s.Mount(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return authv1connect.NewOrgServiceClient(srv.Client(), srv.URL, codec.Option())
}

func as[T any](user string, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	if user != "" {
		req.Header().Set("Authorization", "Bearer "+user)
	}
	return req
}

func code(err error) connect.Code { return connect.CodeOf(err) }

// Every call of OrgService, made over the wire by the people it concerns.
func TestOrgServiceAnswersEachCallOverTheWire(t *testing.T) {
	ctx := t.Context()
	o := openOrgs(t)
	people(t, o, "u1", "u2")
	c := serveHTTP(t, NewServer(o, bearer{}, raftsql.Leading{}))

	_, err := c.ListOrgs(ctx, as("", &authv1.ListOrgsRequest{}))
	require.Equal(t, connect.CodeUnauthenticated, code(err))

	g, err := c.CreateOrg(ctx, as("u1", &authv1.CreateOrgRequest{Name: "acme"}))
	require.NoError(t, err)
	require.Equal(t, authv1.OrgRole_ORG_ROLE_OWNER, g.Msg.GetRole())
	_, err = c.CreateOrg(ctx, as("u2", &authv1.CreateOrgRequest{Name: "acme"}))
	require.Equal(t, connect.CodeAlreadyExists, code(err))
	gs, err := c.ListOrgs(ctx, as("u1", &authv1.ListOrgsRequest{}))
	require.NoError(t, err)
	require.Len(t, gs.Msg.GetOrgs(), 2)

	sp, err := c.CreateSpace(ctx, as("u1", &authv1.CreateSpaceRequest{Org: "acme", Name: "web"}))
	require.NoError(t, err)
	require.Equal(t, "web", sp.Msg.GetName())
	sps, err := c.ListSpaces(ctx, as("u1", &authv1.OrgRequest{Org: "acme"}))
	require.NoError(t, err)
	require.Len(t, sps.Msg.GetSpaces(), 2)

	in, err := c.Invite(ctx, as("u1", &authv1.InviteRequest{Org: "acme", Username: "u2-name", Role: authv1.OrgRole_ORG_ROLE_CONTRIBUTOR}))
	require.NoError(t, err)
	ins, err := c.ListInvitations(ctx, as("u2", &authv1.ListInvitationsRequest{}))
	require.NoError(t, err)
	require.Equal(t, in.Msg.GetId(), ins.Msg.GetInvitations()[0].GetId())
	m, err := c.AcceptInvitation(ctx, as("u2", &authv1.InvitationRequest{Id: in.Msg.GetId()}))
	require.NoError(t, err)
	require.Equal(t, "u2-name", m.Msg.GetUsername())
	in2, err := c.Invite(ctx, as("u1", &authv1.InviteRequest{Org: "acme", Space: "web", Username: "u2-name", Role: authv1.OrgRole_ORG_ROLE_ADMIN}))
	require.NoError(t, err)
	_, err = c.DeclineInvitation(ctx, as("u2", &authv1.InvitationRequest{Id: in2.Msg.GetId()}))
	require.NoError(t, err)

	ms, err := c.ListMembers(ctx, as("u2", &authv1.MembersRequest{Org: "acme"}))
	require.NoError(t, err)
	require.Len(t, ms.Msg.GetMembers(), 2)
	m, err = c.SetMemberRole(ctx, as("u1", &authv1.SetMemberRoleRequest{Org: "acme", Username: "u2-name", Role: authv1.OrgRole_ORG_ROLE_VIEWER}))
	require.NoError(t, err)
	require.Equal(t, authv1.OrgRole_ORG_ROLE_VIEWER, m.Msg.GetRole())

	p, err := c.CreateProject(ctx, as("u1", &authv1.CreateProjectRequest{Org: "acme", Space: "web", Name: "shop"}))
	require.NoError(t, err)
	_, err = c.CreateProject(ctx, as("u2", &authv1.CreateProjectRequest{Org: "acme", Name: "mine"}))
	require.Equal(t, connect.CodePermissionDenied, code(err))
	ps, err := c.ListProjects(ctx, as("u2", &authv1.ListOrgProjectsRequest{Org: "acme"}))
	require.NoError(t, err)
	require.Len(t, ps.Msg.GetProjects(), 1)
	got, err := c.GetProject(ctx, as("u2", &authv1.OrgProjectRequest{Org: "acme", Space: "web", Name: "shop"}))
	require.NoError(t, err)
	require.Equal(t, p.Msg.GetId(), got.Msg.GetId())
	_, err = c.GetProject(ctx, as("u2", &authv1.OrgProjectRequest{Id: "nope"}))
	require.Equal(t, connect.CodeNotFound, code(err))

	_, err = c.DeleteSpace(ctx, as("u1", &authv1.SpaceRequest{Org: "acme", Space: "web"}))
	require.Equal(t, connect.CodeFailedPrecondition, code(err))
	_, err = c.RemoveMember(ctx, as("u1", &authv1.RemoveMemberRequest{Org: "acme", Username: "u2-name"}))
	require.NoError(t, err)
	_, err = c.DeleteOrg(ctx, as("u1", &authv1.OrgRequest{Org: "acme"}))
	require.Equal(t, connect.CodeFailedPrecondition, code(err))
}

func TestEachRefusalIsItsOwnCode(t *testing.T) {
	for err, want := range map[error]connect.Code{
		ErrInvalid:                     connect.CodeInvalidArgument,
		ErrNotFound:                    connect.CodeNotFound,
		ErrTaken:                       connect.CodeAlreadyExists,
		ErrMember:                      connect.CodeAlreadyExists,
		ErrForbidden:                   connect.CodePermissionDenied,
		ErrPersonal:                    connect.CodeFailedPrecondition,
		ErrNotEmpty:                    connect.CodeFailedPrecondition,
		ErrLastOwner:                   connect.CodeFailedPrecondition,
		ErrLastSpace:                   connect.CodeFailedPrecondition,
		replication.ErrNotWriter:       connect.CodeUnavailable,
		errors.New("the disk is gone"): connect.CodeInternal,
		errNoToken:                     connect.CodeUnauthenticated,
	} {
		require.Equal(t, want, code(wire(fmt.Errorf("wrapped: %w", err))), "%v", err)
	}
}

// A node musql says may not write yet refuses a write as one to retry.
func TestAWriteThisNodeMayNotMakeYetIsToBeRetried(t *testing.T) {
	c := serveHTTP(t, NewServer(New(openDB(t, false), &ticking{}, &memCreds{}), bearer{}, raftsql.Leading{}))
	_, err := c.CreateOrg(t.Context(), as("u1", &authv1.CreateOrgRequest{Name: "acme"}))
	require.Equal(t, connect.CodeUnavailable, code(err), "%v", err)
}

// follower is a member of the orgs database's group that does not lead it.
type follower struct {
	*raft.MockCluster
	leader peer.ID
	err    error
}

func (f follower) IsLeader() bool           { return false }
func (f follower) Leader() (peer.ID, error) { return f.leader, f.err }

func (f follower) Leadership() (raft.Leadership, bool) {
	lead, _ := f.MockCluster.Leadership()
	return lead, false
}

// leadingFrom is the orgs database as f's member reaches its leader, from h.
func leadingFrom(f follower, h host.Host) raftsql.Leading {
	return raftsql.Leading{Group: f, Host: h, Protocol: testProtocol, Name: "orgs"}
}

// A write reaching a node that does not lead is made on the leader, with the
// caller's token, once; a read is answered where it lands.
func TestAWriteOffTheLeaderIsMadeOnTheLeader(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	a, b := mn.Mock(ctx), mn.Mock(ctx)
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, b.Host().Connect(ctx, peer.AddrInfo{ID: a.ID(), Addrs: a.Host().Addrs()}))

	leading := openOrgs(t)
	people(t, leading, "u1")
	mux := http.NewServeMux()
	NewServer(leading, bearer{}, raftsql.Leading{}).Mount(mux)
	srv, err := rpc.Listen(ctx, a.Host(), testProtocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })

	following := openOrgs(t)
	c := serveHTTP(t, NewServer(following, bearer{}, leadingFrom(follower{MockCluster: raft.NewMockCluster(), leader: a.ID()}, b.Host())))

	// The write is made on the leader once, which a run whose answer the network may
	// have lost cannot show: such a run is checked for what it may show, and the
	// write made again under another name until a run is carried whole.
	for run := 0; ; run++ {
		name := "acme"
		if run > 0 {
			name = fmt.Sprintf("acme-%d", run)
		}
		faulted := mn.Faulted(a.ID(), b.ID())
		g, err := c.CreateOrg(ctx, as("u1", &authv1.CreateOrgRequest{Name: name}))
		intact := mn.Faulted(a.ID(), b.ID()) == faulted
		if err == nil || intact {
			require.NoError(t, err)
			require.Equal(t, name, g.Msg.GetName())
		} else {
			require.True(t, rpctest.SendAgain(err), "a write the network failed answered %v", err)
		}
		gs, err := leading.Orgs(ctx, "u1")
		require.NoError(t, err)
		made := 0
		for _, g := range gs {
			if g.Name == name {
				made++
			}
		}
		require.LessOrEqual(t, made, 1, "the write was made twice")
		gs, err = following.Orgs(ctx, "u1")
		require.NoError(t, err)
		require.Empty(t, gs, "the write landed where it was refused")
		if g != nil {
			require.Equal(t, 1, made, "the write did not land on the leader")
		}
		if intact {
			break
		}
	}

	_, err = rpctest.Again(t, func() (*connect.Response[authv1.Org], error) {
		return c.CreateOrg(ctx, as("", &authv1.CreateOrgRequest{Name: "anon"}))
	})
	require.Equal(t, connect.CodeUnauthenticated, code(err), "the leader made a write with no caller")

	sent := as("u1", &authv1.CreateOrgRequest{Name: "again"})
	sent.Header().Set(raftsql.SentHeader, "1")
	_, err = c.CreateOrg(ctx, sent)
	require.Equal(t, connect.CodeUnavailable, code(err), "a write already sent on was sent again")

	lost := serveHTTP(t, NewServer(following, bearer{}, leadingFrom(follower{MockCluster: raft.NewMockCluster(), err: raft.ErrNoLeader}, b.Host())))
	_, err = lost.CreateOrg(ctx, as("u1", &authv1.CreateOrgRequest{Name: "other"}))
	require.Equal(t, connect.CodeUnavailable, code(err))

	nowhere := serveHTTP(t, NewServer(following, bearer{}, raftsql.Leading{Group: follower{MockCluster: raft.NewMockCluster(), leader: a.ID()}, Protocol: testProtocol}))
	_, err = nowhere.CreateOrg(ctx, as("u1", &authv1.CreateOrgRequest{Name: "other"}))
	require.Equal(t, connect.CodeUnavailable, code(err), "a node with no host to dial from sent a write on")
}

// forge's writes to a link reaching a node that does not lead are made on the leader.
func TestALinkWriteOffTheLeaderIsMadeOnTheLeader(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	a, b := mn.Mock(ctx), mn.Mock(ctx)
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, b.Host().Connect(ctx, peer.AddrInfo{ID: a.ID(), Addrs: a.Host().Addrs()}))

	leading := openOrgs(t)
	people(t, leading, "u1")
	_, err := leading.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	p, err := leading.Import(ctx, "u1", "acme", "", "shop", "github.com/acme/shop")
	require.NoError(t, err)
	mux := http.NewServeMux()
	NewServer(leading, bearer{}, raftsql.Leading{}).MountLinks(mux)
	srv, err := rpc.Listen(ctx, a.Host(), testProtocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })

	following := http.NewServeMux()
	NewServer(openOrgs(t), bearer{}, leadingFrom(follower{MockCluster: raft.NewMockCluster(), leader: a.ID()}, b.Host())).MountLinks(following)
	fsrv := httptest.NewServer(following)
	t.Cleanup(fsrv.Close)
	c := authv1connect.NewLinkServiceClient(fsrv.Client(), fsrv.URL, codec.Option())

	proven, err := rpctest.Again(t, func() (*connect.Response[authv1.RepositoryLink], error) {
		return c.Prove(ctx, connect.NewRequest(&authv1.ProveLinkRequest{Project: p.ID, Repository: "github.com/acme/shop"}))
	})
	require.NoError(t, err)
	require.NotZero(t, proven.Msg.GetProvenUnix())
	read, err := rpctest.Again(t, func() (*connect.Response[authv1.RepositoryLink], error) {
		return c.KeyRead(ctx, connect.NewRequest(&authv1.KeyReadRequest{Project: p.ID, Repository: "github.com/acme/shop", Refused: true}))
	})
	require.NoError(t, err)
	require.NotZero(t, read.Msg.GetKeyRefusedUnix())
	ls, err := leading.LinksOf(ctx, p.ID, "github.com/acme/shop")
	require.NoError(t, err)
	require.NotZero(t, ls[0].Proven)
	require.NotZero(t, ls[0].KeyRefused, "the writes landed on the leader")

	lost := http.NewServeMux()
	NewServer(openOrgs(t), bearer{}, leadingFrom(follower{MockCluster: raft.NewMockCluster(), err: raft.ErrNoLeader}, b.Host())).MountLinks(lost)
	lsrv := httptest.NewServer(lost)
	t.Cleanup(lsrv.Close)
	lc := authv1connect.NewLinkServiceClient(lsrv.Client(), lsrv.URL, codec.Option())
	_, err = lc.Prove(ctx, connect.NewRequest(&authv1.ProveLinkRequest{Project: p.ID, Repository: "github.com/acme/shop"}))
	require.Equal(t, connect.CodeUnavailable, code(err))
	_, err = lc.KeyRead(ctx, connect.NewRequest(&authv1.KeyReadRequest{Project: p.ID, Repository: "github.com/acme/shop"}))
	require.Equal(t, connect.CodeUnavailable, code(err))
}
