package auth

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/proto/codec"
	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2/authv2connect"
)

// door serves auth's public handler as a node's HTTP would.
func door(t *testing.T, s *Service) string {
	t.Helper()
	srv := httptest.NewServer(s.Public())
	t.Cleanup(srv.Close)
	return srv.URL
}

// A client signs up, signs in, manages the cloud's users, keeps its git tokens and
// works with orgs on auth's door, with nothing but HTTP between them.
func TestTheDoorServesSigningInUsersAndOrgs(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	base := door(t, f.s)

	sessions := authv2connect.NewSessionServiceClient(http.DefaultClient, base, codec.Option())
	in, err := sessions.Login(ctx, connect.NewRequest(&authv2.LoginRequest{Name: "root", Password: f.adminP}))
	require.NoError(t, err)
	tok := in.Msg.GetSession().GetAccessToken()

	users := authv2connect.NewUserServiceClient(http.DefaultClient, base, codec.Option())
	list, err := users.ListUsers(ctx, req(&authv2.ListUsersRequest{}, tok))
	require.NoError(t, err)
	require.NotEmpty(t, list.Msg.GetUsers())

	orgs := authv2connect.NewOrgServiceClient(http.DefaultClient, base, codec.Option())
	_, err = orgs.ListOrgs(ctx, req(&authv2.ListOrgsRequest{}, tok))
	require.NoError(t, err)

	tokens := authv2connect.NewGitTokenServiceClient(http.DefaultClient, base, codec.Option())
	_, err = tokens.ListGitTokens(ctx, req(&authv2.ListGitTokensRequest{}, tok))
	require.NoError(t, err)
}

// What only the cloud's own services call is not on the door: verifying a token,
// reading links and forge's storing of tokens stay on p2p.
func TestTheDoorServesNothingInternal(t *testing.T) {
	f := newFx(t)
	for _, procedure := range []string{authv2connect.IdentityServiceVerifyProcedure, authv2connect.LinkServiceLinksProcedure, authv2connect.ForgeTokenServiceStoreGitTokenProcedure} {
		r, err := http.Post(door(t, f.s)+procedure, "application/proto", strings.NewReader(""))
		require.NoError(t, err)
		r.Body.Close()
		require.Equal(t, http.StatusNotFound, r.StatusCode, procedure)
	}
}

// A browser on the console's origin may call the door; any other origin is told
// nothing that lets it.
func TestTheDoorAdmitsOnlyTheConsolesOrigin(t *testing.T) {
	f := newFx(t)
	base := door(t, f.s)
	preflight := func(origin string) *http.Response {
		r, err := http.NewRequest(http.MethodOptions, base+authv2connect.SessionServiceLoginProcedure, nil)
		require.NoError(t, err)
		r.Header.Set("Origin", origin)
		r.Header.Set("Access-Control-Request-Method", http.MethodPost)
		res, err := http.DefaultClient.Do(r)
		require.NoError(t, err)
		res.Body.Close()
		return res
	}

	ok := preflight("https://console.example")
	require.Equal(t, http.StatusNoContent, ok.StatusCode)
	require.Equal(t, "https://console.example", ok.Header.Get("Access-Control-Allow-Origin"))
	require.Contains(t, ok.Header.Get("Access-Control-Allow-Headers"), "Authorization")
	require.Empty(t, ok.Header.Get("Access-Control-Allow-Credentials"))

	other := preflight("https://elsewhere.example")
	require.Empty(t, other.Header.Get("Access-Control-Allow-Origin"))
}

// The console's origins are its redirects', each once.
func TestOriginsAreTheRedirects(t *testing.T) {
	require.Equal(t, []string{"https://console.example", "http://127.0.0.1:9000"},
		origins([]string{"https://console.example/auth/callback", "https://console.example/other", "http://127.0.0.1:9000/callback", "::not a url"}))
}
