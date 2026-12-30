package auth

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/drivers"
	"github.com/taubyte/tau/pkg/genesis"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/password"
	keyring "github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/keyring/keyringtest"
)

// The users half's fixture: auth started on a node the way an operator runs it,
// beside a keyring, with two forges configured as an operator
// configures them, each served over TLS and trusted through its CA.

// cheap is the Argon2 cost tests hash with.
var cheap = password.Params{Time: 1, Memory: 64, Threads: 1, KeyLen: 32}

// oauthServer is an OAuth provider's token endpoints. A test plays the browser:
// it reads the authorize URL, approves it with a token, and gets the code the
// provider would have redirected with.
type oauthServer struct {
	t *testing.T

	mu      sync.Mutex
	issued  int
	codes   map[string]grant
	devices map[string]*device
	// users is each device sign-in's user code, which the person enters at the
	// provider, to its device code.
	users    map[string]string
	secret   string
	lastForm url.Values
	// rotate makes the provider rotate refresh tokens the way Bitbucket Cloud
	// does: each renewal hands out a new one and spends the one it took.
	rotate   bool
	spent    map[string]bool
	rotation int
	idToken  func(nonce string) string
	// base is where the provider's verification page is, for the device flow.
	base string
}

type grant struct {
	challenge, redirect, nonce string
	token                      string
}

type device struct {
	approved string
	denied   bool
}

func newOAuthServer(t *testing.T) *oauthServer {
	return &oauthServer{t: t, codes: map[string]grant{}, devices: map[string]*device{}, users: map[string]string{}, secret: "client-secret"}
}

func (o *oauthServer) handleDevice(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	o.mu.Lock()
	o.issued++
	code := fmt.Sprintf("dc-%s-%d", r.Form.Get("client_id"), o.issued)
	user := fmt.Sprintf("USER-%04d", o.issued)
	o.devices[code], o.users[user] = &device{}, code
	o.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"device_code": code, "user_code": user, "verification_uri": o.base + "/activate",
		"verification_uri_complete": o.base + "/activate?code=" + user, "interval": 1, "expires_in": 600,
	})
}

// approve plays the browser on an authorize URL: the provider issues code for
// token, and the redirect carries it with the state.
func (o *oauthServer) approve(authURL, token string) (code, state string) {
	u, err := url.Parse(authURL)
	require.NoError(o.t, err)
	q := u.Query()
	o.mu.Lock()
	o.issued++
	code = fmt.Sprintf("code-%d", o.issued)
	o.codes[code] = grant{challenge: q.Get("code_challenge"), redirect: q.Get("redirect_uri"), nonce: q.Get("nonce"), token: token}
	o.mu.Unlock()
	return code, q.Get("state")
}

func (o *oauthServer) handleToken(w http.ResponseWriter, r *http.Request) {
	require.NoError(o.t, r.ParseForm())
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lastForm = r.Form
	fail := func(code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	if r.Form.Get("client_secret") != o.secret {
		fail("invalid_client")
		return
	}
	var token, nonce string
	refresh := "forge-refresh"
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		g, ok := o.codes[r.Form.Get("code")]
		if !ok || g.redirect != r.Form.Get("redirect_uri") || g.challenge != challenge(r.Form.Get("code_verifier")) {
			fail("invalid_grant")
			return
		}
		delete(o.codes, r.Form.Get("code"))
		token, nonce = g.token, g.nonce
	case "urn:ietf:params:oauth:grant-type:device_code":
		d, ok := o.devices[r.Form.Get("device_code")]
		switch {
		case !ok || d.denied:
			fail("access_denied")
			return
		case d.approved == "":
			fail("authorization_pending")
			return
		}
		// A device code is spent once its token is issued, as a forge's is.
		delete(o.devices, r.Form.Get("device_code"))
		token = d.approved
	case "refresh_token":
		rt := r.Form.Get("refresh_token")
		if !strings.HasPrefix(rt, "forge-refresh") || o.spent[rt] {
			fail("invalid_grant")
			return
		}
		token = "renewed-" + rt
		if o.rotate {
			if o.spent == nil {
				o.spent = map[string]bool{}
			}
			o.spent[rt] = true
			o.rotation++
			refresh = fmt.Sprintf("forge-refresh-%d", o.rotation)
		}
	default:
		fail("unsupported_grant_type")
		return
	}
	body := map[string]any{"access_token": token, "token_type": "bearer", "scope": "repo,read:user", "refresh_token": refresh, "expires_in": 3600}
	if o.idToken != nil {
		body["id_token"] = o.idToken(nonce)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// approveDevice is the person entering user at the provider and approving it, as
// the account token stands for.
func (o *oauthServer) approveDevice(user, token string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.devices[o.users[user]].approved = token
}

func (o *oauthServer) deny(user string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.devices[o.users[user]].denied = true
}

// mockForge is a forge served over TLS for auth to be configured with, as an
// operator would, naming its CA: speaking GitHub's API and sign-in, or Gogs' API,
// which signs nobody in. Who a token is, is what the test gave it.
type mockForge struct {
	*oauthServer
	srv    *httptest.Server
	host   string
	ca     string
	driver string

	mu     sync.Mutex
	people map[string]forge.Identity
	broken bool
}

func serveForge(t *testing.T, driver string) *mockForge {
	t.Helper()
	f := &mockForge{oauthServer: newOAuthServer(t), driver: driver, people: map[string]forge.Identity{}}
	mux := http.NewServeMux()
	switch driver {
	case drivers.GitHub:
		mux.HandleFunc("GET /api/v3/user", f.whoami)
		mux.HandleFunc("POST /login/oauth/access_token", f.handleToken)
		mux.HandleFunc("POST /login/device/code", f.handleDevice)
	case drivers.Gogs:
		mux.HandleFunc("GET /api/v1/user", f.whoami)
	}
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	f.host = strings.TrimPrefix(f.srv.URL, "https://")
	f.base = f.srv.URL
	f.ca = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw}))
	return f
}

// give makes token the person who.
func (f *mockForge) give(token string, who forge.Identity) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.people[token] = who
}

func (f *mockForge) breaks(broken bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broken = broken
}

func (f *mockForge) whoami(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	auth := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok {
		token, _ = strings.CutPrefix(auth, "token ")
	}
	who, ok := f.people[token]
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var id int64
	fmt.Sscan(who.Subject, &id)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"login": who.Login, "id": id, "email": who.Email})
}

// configured is the forge as an operator names it.
func (f *mockForge) configured() drivers.Forge {
	return drivers.Forge{Host: f.host, Driver: f.driver, CA: f.ca}
}

type fx struct {
	t      *testing.T
	s      *Service
	n      *node
	mn     *peer.Mocknet
	db     kvdb.Instance
	cloud  cloudSecrets
	ringAt *servicetest.Instance
	ring   *keyringtest.Keyring
	forge  *mockForge
	plain  *mockForge
	cfg    hostConfig
	now    time.Time
	adminP string
}

// newFx is auth started on a node, its users in a store of their own, with a keyring
// on a node of its own, on the boot their nodes found a genesis.yaml giving auth the
// admin's password and the forge app's secret. A forge that signs in and one that
// does not are configured, and the clock stands still until the test moves it. It
// returns once auth has kept those secrets, which it does in the background after
// Start: a test that changed one before then would see the keep undo it.
func newFx(t *testing.T, mutate ...func(*Config)) *fx {
	t.Helper()
	f := unstarted(t, mutate...)
	f.startRing()
	f.startAuth()
	select {
	case <-f.s.keys.genesis:
	case <-time.After(30 * time.Second):
		t.Fatal("auth never kept what genesis.yaml carries for it")
	}
	return f
}

// unstarted is newFx's fixture with neither its keyring nor auth started.
func unstarted(t *testing.T, mutate ...func(*Config)) *fx {
	t.Helper()
	f := &fx{t: t, now: time.Unix(1_800_000_000, 0), adminP: "admin password", mn: peertest.Net(t)}
	f.forge, f.plain = serveForge(t, drivers.GitHub), serveForge(t, drivers.Gogs)
	db, err := kvdbmock.New().New(nil, "auth", 0)
	require.NoError(t, err)
	f.db = db

	cfg := Config{
		Issuer:    "tau:test",
		Admin:     Admin{Name: "root"},
		Forges:    []ForgeApp{{Host: f.forge.host, ClientID: "client-1"}},
		Redirects: []string{"https://console.example/auth/callback"},
		Params:    cheap,
	}
	for _, m := range mutate {
		m(&cfg)
	}
	f.cfg = hostConfig{Auth: cfg, Forges: []drivers.Forge{f.forge.configured(), f.plain.configured()}}

	f.n = f.node()
	h, err := password.New(f.adminP, "", nil, cheap)
	require.NoError(t, err)
	phc, err := h.Encode()
	require.NoError(t, err)
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	f.n.running = append(f.n.running, service.Running{Service: &genesis.File{Key: key, Secrets: map[string]map[string]string{
		Descriptor.Name: {OAuthSecretName(f.forge.host): f.forge.secret, AdminSecret: phc},
	}}})
	f.ringAt = servicetest.New(t, f.mn)
	f.ringAt.Carry(&genesis.File{Key: key})
	return f
}

// startRing starts the fixture's keyring, and waits until auth's node finds it.
func (f *fx) startRing() {
	f.t.Helper()
	f.ring = keyringtest.Serve(f.t, f.ringAt)
	servicetest.Meet(f.t, f.mn, f.n, f.ringAt.Node, keyring.Protocol)
}

// startAuth starts auth on the fixture's node.
func (f *fx) startAuth() {
	f.t.Helper()
	s, err := New(f.n)
	require.NoError(f.t, err)
	f.s = s
	f.t.Cleanup(func() { f.s.Close() })
	require.NoError(f.t, f.s.Start(f.t.Context()))
	f.cloud = cloudSecrets{f.s.secrets}
}

// cloudSecrets is auth's own secrets as a test sets them, under the key auth keeps
// an operator's secrets under.
type cloudSecrets struct{ s *keyring.Secrets }

func (c cloudSecrets) Set(ctx context.Context, name string, v []byte) error {
	return c.s.Set(ctx, cloudKey, name, v)
}
func (c cloudSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	return c.s.Get(ctx, name)
}
func (c cloudSecrets) Delete(ctx context.Context, name string) error { return c.s.Delete(ctx, name) }

// node is a node of the fixture's: its users store, its config, its clock.
func (f *fx) node() *node {
	n := newNode(f.t, f.mn, shared{db: f.db})
	n.now = func() time.Time { return f.now }
	n.auth = f.cfg
	return n
}

// peer is auth on another node of the same cloud: the same users store and sealed
// secrets, the fixture's keyring and auth's first node found through discovery, and
// its own config. Its copy of auth's database catches up from that first node.
func (f *fx) peer(mutate ...func(*Config)) *Service {
	f.t.Helper()
	n := f.node()
	for _, m := range mutate {
		m(&n.auth.Auth)
	}
	servicetest.Meet(f.t, f.mn, n, f.ringAt.Node, keyring.Protocol)
	servicetest.Meet(f.t, f.mn, n, f.n, Protocol)
	s, err := New(n)
	require.NoError(f.t, err)
	f.t.Cleanup(func() { s.Close() })
	require.NoError(f.t, s.Start(f.t.Context()))
	return s
}

// outage stops the keyring for good, as when it loses its quorum: a node holding a
// key in memory still uses it, one holding none cannot open a secret.
func (f *fx) outage() {
	f.t.Helper()
	require.NoError(f.t, f.ring.Close())
}

func (f *fx) sessions() *sessionHandler { return &sessionHandler{f.s} }
func (f *fx) users() *userHandler       { return &userHandler{f.s} }
func (f *fx) identity() *identityHandler {
	return &identityHandler{f.s}
}

func req[T any](msg *T, bearer string) *connect.Request[T] {
	r := connect.NewRequest(msg)
	if bearer != "" {
		r.Header().Set("Authorization", "Bearer "+bearer)
	}
	return r
}

// again is r handled as a caller over the network has it handled: sent again while
// the answer is one the contract says to send again. A handler reaching the keyring
// or another node answers its failure that way.
func again[Req, Res any](t testing.TB, handle func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), r *connect.Request[Req]) (*connect.Response[Res], error) {
	return rpctest.Again(t, func() (*connect.Response[Res], error) { return handle(t.Context(), r) })
}

func code(t *testing.T, err error) connect.Code {
	t.Helper()
	require.Error(t, err)
	var ce *connect.Error
	require.True(t, errors.As(err, &ce), "%v is not a connect error", err)
	return ce.Code()
}

// adminToken signs the built-in admin in.
func (f *fx) adminToken() string {
	f.t.Helper()
	resp, err := again(f.t, f.sessions().Login, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.NoError(f.t, err)
	return resp.Msg.GetSession().GetAccessToken()
}

// local makes a local user and signs them in.
func (f *fx) local(name string, role authv1.Role, caps ...authv1.Capability) (*authv1.User, string) {
	f.t.Helper()
	pw := ""
	for _, c := range caps {
		if c == authv1.Capability_CAPABILITY_LOGIN {
			pw = name + " password"
		}
	}
	u, err := again(f.t, f.users().CreateUser, req(&authv1.CreateUserRequest{Name: name, Role: role, Capabilities: caps, Password: pw}, f.adminToken()))
	require.NoError(f.t, err)
	if pw == "" {
		return u.Msg, ""
	}
	resp, err := again(f.t, f.sessions().Login, req(&authv1.LoginRequest{Name: name, Password: pw}, ""))
	require.NoError(f.t, err)
	return u.Msg, resp.Msg.GetSession().GetAccessToken()
}

func identity(subject, login string) forge.Identity {
	return forge.Identity{Subject: subject, Login: login, Email: login + "@Example.com"}
}

// account signs username up on an admin's invite, and is the account and its
// access token.
func (f *fx) account(username string) (*authv1.User, string) {
	f.t.Helper()
	inv, err := f.users().CreateInvite(f.t.Context(), req(&authv1.CreateInviteRequest{}, f.adminToken()))
	require.NoError(f.t, err)
	in, err := again(f.t, f.sessions().SignUp, req(&authv1.SignUpRequest{Username: username, Password: username + " password", Invite: inv.Msg.GetCode()}, ""))
	require.NoError(f.t, err)
	return in.Msg.GetSession().GetUser(), in.Msg.GetSession().GetAccessToken()
}

// linkedAccount is account, with the forge person token stands for connected to
// it, so the forge may stand in for its password.
func (f *fx) linkedAccount(username, token string) (*authv1.User, string) {
	f.t.Helper()
	u, access := f.account(username)
	_, err := again(f.t, f.sessions().Pasted, req(&authv1.PastedRequest{Provider: f.forge.host, Token: token}, access))
	require.NoError(f.t, err)
	return u, access
}

// dbOutage closes what auth reads and writes its database through, so every call
// that reaches the database fails.
func (f *fx) dbOutage() {
	f.t.Helper()
	require.NoError(f.t, f.s.db.Reads().Close())
	require.NoError(f.t, f.s.db.SQL().Close())
}
