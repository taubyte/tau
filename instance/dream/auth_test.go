//go:build dreaming

package dream_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/taubyte/tau/pkg/clients/git/drivers"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/services/auth"
)

func TestSignInAcrossAFleet(t *testing.T) {
	f, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	hash, err := auth.HashAdminPassword("correct horse battery")
	require.NoError(t, err)

	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:   2,
		Services: []string{service.Keyring, service.Auth},
		Genesis:  map[string]map[string]string{auth.Descriptor.Name: {auth.AdminSecret: hash}},
		Configure: func(_ int, c *instance.Config) {
			c.Forges = []drivers.Forge{{Host: f.Host(), Driver: drivers.GitHub, CA: f.CA()}}
			a, err := instance.SectionAs[auth.Config](*c, service.Auth)
			require.NoError(t, err)
			a.Admin, a.SignUp = auth.Admin{Name: "root"}, auth.SignUpInvite
			c.SetSection(service.Auth, a)
		},
	})
	require.NoError(t, err)
	defer u.Close()
	pids := u.Pids()
	require.Len(t, pids, 2)

	dial := func(i int) (authv1connect.SessionServiceClient, authv1connect.UserServiceClient, authv1connect.IdentityServiceClient) {
		target, err := libp2ppeer.Decode(pids[i])
		require.NoError(t, err)
		c, err := rpc.NewClient(u.Peers()[1-i].Host(), target, auth.Protocol)
		require.NoError(t, err)
		t.Cleanup(c.Close)
		return authv1connect.NewSessionServiceClient(c.HTTP(), c.URL()),
			authv1connect.NewUserServiceClient(c.HTTP(), c.URL()),
			authv1connect.NewIdentityServiceClient(c.HTTP(), c.URL())
	}
	s0, u0, id0 := dial(0)
	s1, _, id1 := dial(1)
	ctx := t.Context()

	// The vault needs its peers before the first key can be made.
	var admin *authv1.SignedIn
	var last error
	assert.Eventually(t, func() bool {
		resp, err := s0.Login(ctx, connect.NewRequest(&authv1.LoginRequest{Name: "root", Password: "correct horse battery"}))
		last = err
		if err != nil {
			return false
		}
		admin = resp.Msg
		return true
	}, 60*time.Second, time.Second, "the admin signs in once the vault answers")
	require.NoError(t, last)

	inv, err := rpctest.Again(t, func() (*connect.Response[authv1.Invite], error) {
		req := connect.NewRequest(&authv1.CreateInviteRequest{Note: "fleet"})
		req.Header().Set("Authorization", "Bearer "+admin.GetSession().GetAccessToken())
		return u0.CreateInvite(ctx, req)
	})
	require.NoError(t, err)

	// Signed up on the other node, which hands the write to the node leading auth's
	// database; then the forge account is connected to it there.
	var signedUp *authv1.SignedIn
	require.Eventually(t, func() bool {
		resp, err := s1.SignUp(ctx, connect.NewRequest(&authv1.SignUpRequest{Username: "person", Password: "a person's password", Invite: inv.Msg.GetCode()}))
		if err != nil {
			return false
		}
		signedUp = resp.Msg
		return true
	}, 60*time.Second, time.Second, "the other node signs up through the leader")
	connected, err := rpctest.Again(t, func() (*connect.Response[authv1.SignedIn], error) {
		link := connect.NewRequest(&authv1.PastedRequest{Provider: f.Host(), Token: f.TokenString()})
		link.Header().Set("Authorization", "Bearer "+signedUp.GetSession().GetAccessToken())
		return s1.Pasted(ctx, link)
	})
	require.NoError(t, err)
	require.Nil(t, connected.Msg.GetSession())

	// The forge stands in for the account's password, on either node, once the
	// link has replicated there.
	var person *authv1.SignedIn
	require.Eventually(t, func() bool {
		resp, err := s0.Pasted(ctx, connect.NewRequest(&authv1.PastedRequest{Provider: f.Host(), Token: f.TokenString(), Username: "person"}))
		if err != nil {
			return false
		}
		person = resp.Msg
		return true
	}, 60*time.Second, time.Second, "the link replicates to the other node")
	require.Equal(t, "person", person.GetSession().GetUser().GetName())

	// Every node verifies every token, whichever node signed it.
	require.Eventually(t, func() bool {
		for _, id := range []authv1connect.IdentityServiceClient{id0, id1} {
			for _, in := range []*authv1.SignedIn{admin, signedUp, person} {
				who, err := id.Verify(ctx, connect.NewRequest(&authv1.VerifyRequest{Token: in.GetSession().GetAccessToken()}))
				if err != nil || who.Msg.GetUser().GetId() != in.GetSession().GetUser().GetId() {
					return false
				}
			}
		}
		return true
	}, 60*time.Second, time.Second, "each node's signing key and user reach the other")

	// And the forge identity is now admitted without a tau token, on either.
	admit := func(subject string) (*connect.Response[authv1.Admission], error) {
		return rpctest.Again(t, func() (*connect.Response[authv1.Admission], error) {
			return id0.Admit(ctx, connect.NewRequest(&authv1.Caller{Forge: f.Host(), Subject: subject}))
		})
	}
	a, err := admit(fake.Subject)
	require.NoError(t, err)
	require.True(t, a.Msg.GetAdmitted())
	a, err = admit("stranger")
	require.NoError(t, err)
	require.False(t, a.Msg.GetAdmitted())

	// The forge credential comes back to the client beside the tau token,
	// never inside it.
	require.Equal(t, f.TokenString(), person.GetForge().GetAccessToken())
	require.Equal(t, f.Host(), person.GetConnection().GetHost())
	require.Equal(t, authv1.SignInLink_SIGN_IN_LINK_THIS_USER, person.GetConnection().GetSignIn())
	require.NotContains(t, person.GetSession().GetAccessToken(), f.TokenString())
	require.NotContains(t, person.GetSession().GetRefreshToken(), f.TokenString())
}

// The admin's password comes in genesis.yaml; a cloud whose first boot was given none
// refuses the admin as having none.
func TestTheAdminIsRefusedWhenGenesisYamlGaveItNoPassword(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:   2,
		Services: []string{service.Keyring, service.Auth},
		Configure: func(_ int, c *instance.Config) {
			a, err := instance.SectionAs[auth.Config](*c, service.Auth)
			require.NoError(t, err)
			a.Admin = auth.Admin{Name: "root"}
			c.SetSection(service.Auth, a)
		},
	})
	require.NoError(t, err)
	defer u.Close()
	pids := u.Pids()
	require.Len(t, pids, 2)

	targets := make([]libp2ppeer.ID, len(pids))
	for i, p := range pids {
		targets[i], err = libp2ppeer.Decode(p)
		require.NoError(t, err)
	}
	c, err := rpc.NewClient(u.Peers()[1].Host(), targets[0], auth.Protocol)
	require.NoError(t, err)
	defer c.Close()
	sessions := authv1connect.NewSessionServiceClient(c.HTTP(), c.URL())
	ctx := t.Context()
	login := func() error {
		_, err := sessions.Login(ctx, connect.NewRequest(&authv1.LoginRequest{Name: "root", Password: "correct horse battery"}))
		return err
	}

	var last error
	assert.Eventually(t, func() bool {
		last = login()
		return connect.CodeOf(last) == connect.CodeNotFound
	}, 60*time.Second, time.Second, "the admin is refused as having no password")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(last), "%v", last)
	require.ErrorContains(t, last, "the admin has no password")
}

// A client reaches auth's door over HTTP alone, at the loopback address dream serves
// it on, signs in there, and the session holds on the other node's door.
func TestAuthsDoorIsReachedOverHTTP(t *testing.T) {
	hash, err := auth.HashAdminPassword("correct horse battery")
	require.NoError(t, err)
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:   2,
		Services: []string{service.Keyring, service.Auth},
		Genesis:  map[string]map[string]string{auth.Descriptor.Name: {auth.AdminSecret: hash}},
		Configure: func(_ int, c *instance.Config) {
			a, err := instance.SectionAs[auth.Config](*c, service.Auth)
			require.NoError(t, err)
			a.Admin = auth.Admin{Name: "root"}
			c.SetSection(service.Auth, a)
		},
	})
	require.NoError(t, err)
	defer u.Close()

	door := func(i int) string {
		a := u.DoorAddr(u.Pids()[i], service.Auth)
		require.NotNil(t, a, "dream serves no door for auth")
		return "http://" + a.String()
	}
	in, err := authv1connect.NewSessionServiceClient(http.DefaultClient, door(0), codec.Option()).
		Login(t.Context(), connect.NewRequest(&authv1.LoginRequest{Name: "root", Password: "correct horse battery"}))
	require.NoError(t, err)
	who := connect.NewRequest(&authv1.WhoamiRequest{})
	who.Header().Set("Authorization", "Bearer "+in.Msg.GetSession().GetAccessToken())
	me, err := authv1connect.NewSessionServiceClient(http.DefaultClient, door(1), codec.Option()).Whoami(t.Context(), who)
	require.NoError(t, err)
	require.Equal(t, auth.AdminID, me.Msg.GetId())
	require.Nil(t, u.DoorAddr(u.Pids()[0], service.Keyring), "a service that is not public got a door")
}
