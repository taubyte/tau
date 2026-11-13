//go:build dreaming

package dream_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/forge/drivers"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/forge/fake"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2/authv2connect"
	secretsv2 "github.com/taubyte/tau/pkg/proto/gen/tau/secrets/v2"
	"github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/secrets"
)

func TestSignInAcrossAFleet(t *testing.T) {
	f, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	hash, err := auth.HashAdminPassword("correct horse battery")
	require.NoError(t, err)
	adminSecret, err := secrets.Sealed(secrets.Ref{Scope: secrets.Cloud(auth.VaultService), Name: auth.AdminSecret}, []byte(hash), time.Now())
	require.NoError(t, err)

	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:   2,
		Services: []string{instance.Stats, instance.Secrets, instance.Auth},
		Secrets:  []*secretsv2.InitSecret{adminSecret},
		Configure: func(_ int, c *instance.Config) {
			c.Forges = []drivers.Forge{{Host: f.Host(), Driver: drivers.GitHub, CA: f.CA()}}
			c.Auth.Admin = auth.Admin{Name: "root"}
			c.Auth.SignUp = auth.SignUpInvite
		},
	})
	require.NoError(t, err)
	defer u.Close()
	pids := u.Pids()
	require.Len(t, pids, 2)

	dial := func(i int) (authv2connect.SessionServiceClient, authv2connect.UserServiceClient, authv2connect.IdentityServiceClient) {
		target, err := libp2ppeer.Decode(pids[i])
		require.NoError(t, err)
		c, err := rpc.NewClient(u.Peers()[1-i].Host(), target, auth.Protocol)
		require.NoError(t, err)
		t.Cleanup(c.Close)
		return authv2connect.NewSessionServiceClient(c.HTTP(), c.URL()),
			authv2connect.NewUserServiceClient(c.HTTP(), c.URL()),
			authv2connect.NewIdentityServiceClient(c.HTTP(), c.URL())
	}
	s0, u0, id0 := dial(0)
	s1, _, id1 := dial(1)
	ctx := t.Context()

	// The vault needs its members before the first key can be made.
	var admin *authv2.SignedIn
	var last error
	assert.Eventually(t, func() bool {
		resp, err := s0.Login(ctx, connect.NewRequest(&authv2.LoginRequest{Name: "root", Password: "correct horse battery"}))
		last = err
		if err != nil {
			return false
		}
		admin = resp.Msg
		return true
	}, 60*time.Second, time.Second, "the admin signs in once the vault answers")
	require.NoError(t, last)

	req := connect.NewRequest(&authv2.CreateInviteRequest{Note: "fleet"})
	req.Header().Set("Authorization", "Bearer "+admin.GetSession().GetAccessToken())
	inv, err := u0.CreateInvite(ctx, req)
	require.NoError(t, err)

	// Signed up on the other node, which hands the write to the node leading auth's
	// database; then the forge account is connected to it there.
	var signedUp *authv2.SignedIn
	require.Eventually(t, func() bool {
		resp, err := s1.SignUp(ctx, connect.NewRequest(&authv2.SignUpRequest{Username: "person", Password: "a person's password", Invite: inv.Msg.GetCode()}))
		if err != nil {
			return false
		}
		signedUp = resp.Msg
		return true
	}, 60*time.Second, time.Second, "the other node signs up through the leader")
	link := connect.NewRequest(&authv2.PastedRequest{Provider: f.Host(), Token: f.TokenString()})
	link.Header().Set("Authorization", "Bearer "+signedUp.GetSession().GetAccessToken())
	connected, err := s1.Pasted(ctx, link)
	require.NoError(t, err)
	require.Nil(t, connected.Msg.GetSession())

	// The forge stands in for the account's password, on either node, once the
	// link has replicated there.
	var person *authv2.SignedIn
	require.Eventually(t, func() bool {
		resp, err := s0.Pasted(ctx, connect.NewRequest(&authv2.PastedRequest{Provider: f.Host(), Token: f.TokenString(), Username: "person"}))
		if err != nil {
			return false
		}
		person = resp.Msg
		return true
	}, 60*time.Second, time.Second, "the link replicates to the other node")
	require.Equal(t, "person", person.GetSession().GetUser().GetName())

	// Every node verifies every token, whichever node signed it.
	require.Eventually(t, func() bool {
		for _, id := range []authv2connect.IdentityServiceClient{id0, id1} {
			for _, in := range []*authv2.SignedIn{admin, signedUp, person} {
				who, err := id.Verify(ctx, connect.NewRequest(&authv2.VerifyRequest{Token: in.GetSession().GetAccessToken()}))
				if err != nil || who.Msg.GetUser().GetId() != in.GetSession().GetUser().GetId() {
					return false
				}
			}
		}
		return true
	}, 60*time.Second, time.Second, "each node's signing key and user reach the other")

	// And the forge identity is now admitted without a tau token, on either.
	a, err := id0.Admit(ctx, connect.NewRequest(&authv2.Caller{Forge: f.Host(), Subject: fake.Subject}))
	require.NoError(t, err)
	require.True(t, a.Msg.GetAdmitted())
	a, err = id0.Admit(ctx, connect.NewRequest(&authv2.Caller{Forge: f.Host(), Subject: "stranger"}))
	require.NoError(t, err)
	require.False(t, a.Msg.GetAdmitted())

	// The forge credential comes back to the client beside the tau token,
	// never inside it.
	require.Equal(t, f.TokenString(), person.GetForge().GetAccessToken())
	require.Equal(t, f.Host(), person.GetConnection().GetHost())
	require.Equal(t, authv2.SignInLink_SIGN_IN_LINK_THIS_USER, person.GetConnection().GetSignIn())
	require.NotContains(t, person.GetSession().GetAccessToken(), f.TokenString())
	require.NotContains(t, person.GetSession().GetRefreshToken(), f.TokenString())
}

func TestTheAdminSignsInOnceItsPasswordIsWritten(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:   2,
		Services: []string{instance.Stats, instance.Secrets, instance.Auth},
		Configure: func(_ int, c *instance.Config) {
			c.Auth.Admin = auth.Admin{Name: "root"}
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
	sessions := authv2connect.NewSessionServiceClient(c.HTTP(), c.URL())
	ctx := t.Context()
	login := func() error {
		_, err := sessions.Login(ctx, connect.NewRequest(&authv2.LoginRequest{Name: "root", Password: "correct horse battery"}))
		return err
	}

	var last error
	assert.Eventually(t, func() bool {
		last = login()
		return connect.CodeOf(last) == connect.CodeNotFound
	}, 60*time.Second, time.Second, "the admin is refused as not set once the vault answers")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(last), "%v", last)
	require.ErrorContains(t, last, "the admin has no password in the secrets service yet")

	vault, err := secrets.NewClient(u.Peers()[1].Host(), secrets.Peers(targets))
	require.NoError(t, err)
	defer vault.Close()
	hash, err := auth.HashAdminPassword("correct horse battery")
	require.NoError(t, err)
	require.NoError(t, vault.Set(ctx, secrets.Ref{Scope: secrets.Cloud(auth.VaultService), Name: auth.AdminSecret}, []byte(hash)))

	require.NoError(t, login())
}

// A client reaches auth's door over HTTP alone, at the loopback address dream serves
// it on (D111), signs in there, and the session holds on the other node's door.
func TestAuthsDoorIsReachedOverHTTP(t *testing.T) {
	hash, err := auth.HashAdminPassword("correct horse battery")
	require.NoError(t, err)
	adminSecret, err := secrets.Sealed(secrets.Ref{Scope: secrets.Cloud(auth.VaultService), Name: auth.AdminSecret}, []byte(hash), time.Now())
	require.NoError(t, err)
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies:    2,
		Services:  []string{instance.Stats, instance.Secrets, instance.Auth},
		Secrets:   []*secretsv2.InitSecret{adminSecret},
		Configure: func(_ int, c *instance.Config) { c.Auth.Admin = auth.Admin{Name: "root"} },
	})
	require.NoError(t, err)
	defer u.Close()

	door := func(i int) string {
		a := u.DoorAddr(u.Pids()[i], instance.Auth)
		require.NotNil(t, a, "dream serves no door for auth")
		return "http://" + a.String()
	}
	in, err := authv2connect.NewSessionServiceClient(http.DefaultClient, door(0), codec.Option()).
		Login(t.Context(), connect.NewRequest(&authv2.LoginRequest{Name: "root", Password: "correct horse battery"}))
	require.NoError(t, err)
	who := connect.NewRequest(&authv2.WhoamiRequest{})
	who.Header().Set("Authorization", "Bearer "+in.Msg.GetSession().GetAccessToken())
	me, err := authv2connect.NewSessionServiceClient(http.DefaultClient, door(1), codec.Option()).Whoami(t.Context(), who)
	require.NoError(t, err)
	require.Equal(t, auth.AdminID, me.Msg.GetId())
	require.Nil(t, u.DoorAddr(u.Pids()[0], instance.Stats), "a service that is not public got a door")
}
