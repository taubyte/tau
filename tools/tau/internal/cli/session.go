package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/tools/tau/internal/api"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

// session.go is signing in to a cloud and to forges. The profile holds the tau
// token, its refresh token, and the forge credentials per host; the cloud keeps
// none.

// profileClient is a client for profile name that renews its token and saves
// the renewal, unless the token came from $TAU_TOKEN.
func profileClient(env Env, cfg *config.Config, name string, p config.Profile) (*api.Client, error) {
	anon, err := api.New(doors(p), nil, env.HTTP)
	if err != nil {
		return nil, err
	}
	tokens := &api.Refreshing{
		Token: p.Token, Expires: p.Expires, Refresh: p.Refresh,
		Sessions: anon.Anonymous(),
		Now:      func() int64 { return time.Now().Unix() },
		Save:     profileSaver(env, cfg, name, p.Token),
	}
	return api.New(doors(p), tokens, env.HTTP)
}

// doors is where profile p's cloud is reached.
func doors(p config.Profile) api.Doors { return api.Doors(p.Doors()) }

// flagDoors are the addresses cmd's flags name.
func flagDoors(cmd *cobra.Command) config.Doors {
	return config.Doors{Auth: flagString(cmd, "auth"), PLM: flagString(cmd, "plm"), Control: flagString(cmd, "control")}
}

// resolve is the profile cmd runs against, its flags laid over it.
func resolve(cmd *cobra.Command, cfg *config.Config) (string, config.Profile, error) {
	return cfg.Resolve(flagString(cmd, "profile"), flagString(cmd, "cloud"), flagDoors(cmd))
}

// profileSaver writes each token Refreshing keeps to profile name, unless it came
// from $TAU_TOKEN. start is the token held when this process read the profile. It
// compares against the file on disk: if it still holds what this process last
// saw, the save stands; otherwise only if it supersedes (api.Supersedes).
func profileSaver(env Env, cfg *config.Config, name, start string) func(token string, expires int64, refresh string) {
	if os.Getenv(config.EnvToken) != "" {
		return func(string, int64, string) {}
	}
	ours := start
	return func(token string, expires int64, refresh string) {
		disk, err := config.Load(cfg.File())
		if err != nil {
			fmt.Fprintf(env.Stderr, "warning: saving the renewed token: %v\n", err)
			return
		}
		cur := disk.Profiles[name]
		if cur.Token != ours && !api.Supersedes(token, cur.Token) {
			return
		}
		cur.Token, cur.Expires, cur.Refresh = token, expires, refresh
		disk.Profiles[name] = cur
		cfg.Profiles[name] = cur
		if err := disk.Save(); err != nil {
			fmt.Fprintf(env.Stderr, "warning: saving the renewed token: %v\n", err)
			return
		}
		ours = token
	}
}

// keep stores sess as profile name's token, and the forge credential the
// sign-in obtained. A new sign-in may be another user, so the forge
// credentials of the last one go.
func keep(cfg *config.Config, name string, sess *authv1.Session, f *authv1.ForgeToken, use bool) error {
	p := cfg.Profiles[name]
	p.Token, p.Expires, p.Refresh = sess.GetAccessToken(), sess.GetAccessExpiresUnix(), sess.GetRefreshToken()
	p.Forges = nil
	cfg.Profiles[name] = p
	setForge(cfg, name, f)
	if use || cfg.Current == "" {
		cfg.Current = name
	}
	return cfg.Save()
}

// browse opens url with the platform's opener.
func browse(url string) error {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", url)
	case "windows":
		c = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		c = exec.Command("xdg-open", url)
	}
	return c.Start()
}

func readLine(r io.Reader, what string) (string, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("reading the %s from stdin: nothing there", what)
	}
	if v := strings.TrimSpace(line); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("the %s is empty", what)
}

// signIn is one sign-in or connection, through sessions — anonymous for a
// sign-in, carrying the tau token for a connection.
type signIn struct {
	cmd      *cobra.Command
	env      Env
	sessions interface {
		Authorize(context.Context, *connect.Request[authv1.AuthorizeRequest]) (*connect.Response[authv1.AuthorizeResponse], error)
		Exchange(context.Context, *connect.Request[authv1.ExchangeRequest]) (*connect.Response[authv1.SignedIn], error)
		DeviceStart(context.Context, *connect.Request[authv1.DeviceStartRequest]) (*connect.Response[authv1.DeviceStartResponse], error)
		DevicePoll(context.Context, *connect.Request[authv1.DevicePollRequest]) (*connect.Response[authv1.DevicePollResponse], error)
		Pasted(context.Context, *connect.Request[authv1.PastedRequest]) (*connect.Response[authv1.SignedIn], error)
	}
	// username is the account a sign-in is to; a connection names none.
	username string
}

// browser signs in through provider with a loopback redirect (RFC 8252).
func (s signIn) browser(provider string) (*authv1.SignedIn, error) {
	ctx, cancel := context.WithTimeout(s.cmd.Context(), flagDuration(s.cmd, "timeout"))
	defer cancel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer l.Close()
	redirect := "http://" + l.Addr().String() + "/callback"

	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	verifier := base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	az, err := s.sessions.Authorize(ctx, connect.NewRequest(&authv1.AuthorizeRequest{
		Provider: provider, RedirectUri: redirect, BindingChallenge: base64.RawURLEncoding.EncodeToString(sum[:]), Username: s.username,
	}))
	if err != nil {
		return nil, err
	}

	type callback struct{ code, state, err string }
	got := make(chan callback, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		select {
		case got <- callback{q.Get("code"), q.Get("state"), q.Get("error")}:
		default:
		}
		io.WriteString(w, "Signed in. You can close this tab and go back to the terminal.\n")
	})}
	go srv.Serve(l)
	defer srv.Close()

	url := az.Msg.GetUrl()
	fmt.Fprintf(s.env.Stderr, "Open this URL to sign in with %s:\n  %s\n", provider, url)
	if s.env.Browse != nil {
		if err := s.env.Browse(url); err != nil {
			fmt.Fprintf(s.env.Stderr, "(could not open a browser: %v)\n", err)
		}
	}
	var cb callback
	select {
	case cb = <-got:
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for the sign-in to come back: %w", ctx.Err())
	}
	switch {
	case cb.err != "":
		return nil, fmt.Errorf("%s refused the sign-in: %s", provider, cb.err)
	case cb.state != az.Msg.GetState():
		return nil, errors.New("the sign-in came back for another request; try again")
	}
	in, err := s.sessions.Exchange(ctx, connect.NewRequest(&authv1.ExchangeRequest{State: cb.state, Code: cb.code, BindingVerifier: verifier}))
	if err != nil {
		return nil, err
	}
	return in.Msg, nil
}

// device signs in with the device flow (RFC 8628).
func (s signIn) device(provider string) (*authv1.SignedIn, error) {
	ctx, cancel := context.WithTimeout(s.cmd.Context(), flagDuration(s.cmd, "timeout"))
	defer cancel()
	start, err := s.sessions.DeviceStart(ctx, connect.NewRequest(&authv1.DeviceStartRequest{Provider: provider, Username: s.username}))
	if err != nil {
		return nil, err
	}
	d := start.Msg
	fmt.Fprintf(s.env.Stderr, "Go to %s and enter the code %s\n", d.GetVerificationUri(), d.GetUserCode())
	if s.env.Browse != nil && d.GetVerificationUriComplete() != "" {
		s.env.Browse(d.GetVerificationUriComplete())
	}
	for {
		poll, err := s.sessions.DevicePoll(ctx, connect.NewRequest(&authv1.DevicePollRequest{Provider: provider, DeviceCode: d.GetDeviceCode()}))
		if err != nil {
			return nil, err
		}
		if !poll.Msg.GetPending() {
			return poll.Msg.GetSignedIn(), nil
		}
		select {
		case <-time.After(time.Duration(max(poll.Msg.GetIntervalSeconds(), 1)) * time.Second):
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the device sign-in: %w", ctx.Err())
		}
	}
}

// pasted signs in with a forge token the developer already holds.
func (s signIn) pasted(provider, token string) (*authv1.SignedIn, error) {
	in, err := s.sessions.Pasted(s.cmd.Context(), connect.NewRequest(&authv1.PastedRequest{Provider: provider, Token: token, Username: s.username}))
	if err != nil {
		return nil, err
	}
	return in.Msg, nil
}

// forgeToken is a pasted forge token: --forge-token, stdin with --paste, or
// asked for.
func forgeTokenFlag(cmd *cobra.Command, env Env, host string) (string, bool, error) {
	switch {
	case flagString(cmd, "forge-token") != "":
		return flagString(cmd, "forge-token"), true, nil
	case flagBool(cmd, "paste"):
		v, err := readLine(env.Stdin, "forge token")
		return v, true, err
	}
	return "", false, nil
}

// through runs the flow cmd's flags name for provider.
func (s signIn) through(provider string, p *authv1.Provider) (*authv1.SignedIn, error) {
	tok, pasted, err := forgeTokenFlag(s.cmd, s.env, provider)
	switch {
	case err != nil:
		return nil, err
	case pasted:
		return s.pasted(provider, tok)
	case flagBool(s.cmd, "device"):
		return s.device(provider)
	case p != nil && !p.GetBrowser() && p.GetDevice():
		return s.device(provider)
	case p != nil && !p.GetBrowser() && p.GetPasted() && prompting(s.cmd, s.env):
		tok, err := s.env.Prompter.Secret(provider+" token", "a token "+provider+" accepts, with write access to your repositories")
		if err != nil {
			return nil, err
		}
		return s.pasted(provider, tok)
	case p != nil && !p.GetBrowser():
		return nil, fmt.Errorf("%s offers no browser sign-in here: pass --paste with a token on stdin", provider)
	}
	return s.browser(provider)
}

func providerNamed(ps []*authv1.Provider, id string) *authv1.Provider {
	for _, p := range ps {
		if p.GetId() == id {
			return p
		}
	}
	return nil
}

func addFlowFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("device", false, "use the device flow instead of a browser redirect")
	cmd.Flags().Bool("paste", false, "read a forge token from stdin instead of signing in through a browser")
	cmd.Flags().String("forge-token", "", "a forge token to sign in with (prefer --paste: a flag lands in shell history)")
	cmd.Flags().Duration("timeout", 5*time.Minute, "how long to wait for a browser or device sign-in")
}

func signedInText(env Env, cloud string, in *authv1.SignedIn) string {
	t := theme(env)
	var b strings.Builder
	b.WriteString(t.Done(fmt.Sprintf("signed in to %s as %s", cloud, in.GetSession().GetUser().GetName())))
	if c := in.GetConnection(); c != nil {
		fmt.Fprintf(&b, "  %s %s\n", t.Muted.Render("signed in with"), c.GetHost()+" ("+c.GetLogin()+")")
	}
	return b.String()
}

type sessionJSON struct {
	Profile    string             `json:"profile"`
	Cloud      string             `json:"cloud"`
	ID         string             `json:"id,omitempty"`
	User       string             `json:"user"`
	Role       string             `json:"role,omitempty"`
	Connection *authv1.Connection `json:"connection,omitempty"`
}

func sessionOut(name, cloud string, in *authv1.SignedIn) sessionJSON {
	u := in.GetSession().GetUser()
	return sessionJSON{Profile: name, Cloud: cloud, ID: u.GetId(), User: u.GetName(), Role: roleName(u.GetRole()), Connection: in.GetConnection()}
}

// profileTo is the profile --profile names, on the cloud --cloud names or the
// profile already has, with a client to it carrying no credential.
func profileTo(cmd *cobra.Command, env Env) (*config.Config, string, config.Profile, *api.Client, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, "", config.Profile{}, nil, err
	}
	name := flagString(cmd, "profile")
	if name == "" {
		name = config.DefaultProfile
	}
	p := cfg.Profiles[name].Over(flagString(cmd, "cloud"), flagDoors(cmd))
	if p.Cloud == "" {
		if p.Cloud, err = need(cmd, env, "cloud", "Cloud (its domain, e.g. example.com)", validCloud); err != nil {
			return nil, "", config.Profile{}, nil, err
		}
	}
	if err := validCloud(p.Cloud); err != nil {
		return nil, "", config.Profile{}, nil, err
	}
	cfg.Profiles[name] = p
	anon, err := api.New(doors(p), nil, env.HTTP)
	if err != nil {
		return nil, "", config.Profile{}, nil, err
	}
	return cfg, name, p, anon, nil
}

// loginCommand signs in to a cloud and keeps the tau token as a profile.
func loginCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "login",
		Short: "sign in to a cloud",
		Long: "Signs in to the account --name names, with its password (--password-stdin) or through a\n" +
			"provider linked to it (--sso <provider>: a browser redirect to this machine, --device, or\n" +
			"--paste a forge token on stdin), or with an API token (--token-stdin). The cloud's tau token\n" +
			"is stored 0600 in the user config directory.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, name, p, anon, err := profileTo(cmd, env)
			if err != nil {
				return err
			}

			// AN API TOKEN is kept as it is, once the cloud says who it is.
			if tok, ok, err := apiTokenFlag(cmd, env); err != nil {
				return err
			} else if ok {
				who, err := anon.Anonymous().Whoami(cmd.Context(), bearerReq(&authv1.WhoamiRequest{}, tok))
				if err != nil {
					return err
				}
				if err := keep(cfg, name, &authv1.Session{AccessToken: tok}, nil, flagBool(cmd, "use")); err != nil {
					return err
				}
				in := &authv1.SignedIn{Session: &authv1.Session{User: who.Msg}}
				return emit(cmd, env, sessionOut(name, p.Cloud, in), signedInText(env, p.Cloud, in))
			}

			s := signIn{cmd: cmd, env: env, sessions: anon.Anonymous()}
			var in *authv1.SignedIn
			provider := flagString(cmd, "sso")
			user := flagString(cmd, "name")
			switch {
			case provider != "":
				ps, err := anon.Anonymous().Providers(cmd.Context(), connect.NewRequest(&authv1.ProvidersRequest{}))
				if err != nil {
					return err
				}
				if s.username, err = need(cmd, env, "name", "User", nil); err != nil {
					return err
				}
				if in, err = s.through(provider, providerNamed(ps.Msg.GetProviders(), provider)); err != nil {
					return err
				}
			case user != "" || flagBool(cmd, "password-stdin"):
				if in, err = passwordLogin(cmd, env, anon, user); err != nil {
					return err
				}
			case prompting(cmd, env):
				ps, err := anon.Anonymous().Providers(cmd.Context(), connect.NewRequest(&authv1.ProvidersRequest{}))
				if err != nil {
					return err
				}
				if s.username, err = need(cmd, env, "name", "User", nil); err != nil {
					return err
				}
				var options []string
				if ps.Msg.GetPassword() {
					options = append(options, "password")
				}
				for _, pr := range ps.Msg.GetProviders() {
					options = append(options, pr.GetId())
				}
				pick, err := env.Prompter.Select("Sign in with", options)
				if err != nil {
					return err
				}
				if pick == "password" {
					in, err = passwordLogin(cmd, env, anon, s.username)
				} else {
					in, err = s.through(pick, providerNamed(ps.Msg.GetProviders(), pick))
				}
				if err != nil {
					return err
				}
			default:
				return errors.New("say how to sign in: --name with --password-stdin or --sso <provider>, or --token-stdin")
			}
			if err := keep(cfg, name, in.GetSession(), in.GetForge(), flagBool(cmd, "use")); err != nil {
				return err
			}
			return emit(cmd, env, sessionOut(name, p.Cloud, in), signedInText(env, p.Cloud, in))
		},
	}
	cmd.Flags().String("name", "", "the account to sign in to")
	cmd.Flags().Bool("password-stdin", false, "read the password from stdin")
	cmd.Flags().String("sso", "", "sign in through this provider (a forge host, or an OIDC provider's name)")
	cmd.Flags().String("token", "", "an API token (prefer --token-stdin: a flag lands in shell history)")
	cmd.Flags().Bool("token-stdin", false, "read an API token from stdin")
	cmd.Flags().Bool("use", true, "make this the current profile")
	addFlowFlags(cmd)
	return cmd
}

// signupCommand makes an account on a cloud, signed in, and keeps its tau token
// as a profile.
func signupCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "signup",
		Short: "make an account on a cloud",
		Long: "Makes the account --name names, with a password (--password-stdin), bringing an invite\n" +
			"code (--invite) on an invite-only cloud, and signs in to it. A forge connected to it\n" +
			"afterwards (tau forge connect) signs in to it in place of the password.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, name, p, anon, err := profileTo(cmd, env)
			if err != nil {
				return err
			}
			user, err := need(cmd, env, "name", "User", nil)
			if err != nil {
				return err
			}
			pw, err := readPassword(cmd, env)
			if err != nil {
				return err
			}
			in, err := anon.Anonymous().SignUp(cmd.Context(), connect.NewRequest(&authv1.SignUpRequest{
				Username: user, Password: pw, Email: flagString(cmd, "email"), Invite: flagString(cmd, "invite"),
			}))
			if err != nil {
				return err
			}
			if err := keep(cfg, name, in.Msg.GetSession(), nil, flagBool(cmd, "use")); err != nil {
				return err
			}
			return emit(cmd, env, sessionOut(name, p.Cloud, in.Msg), signedInText(env, p.Cloud, in.Msg))
		},
	}
	cmd.Flags().String("name", "", "the account's username")
	cmd.Flags().Bool("password-stdin", false, "read the password from stdin")
	cmd.Flags().String("email", "", "the account's email address")
	cmd.Flags().String("invite", "", "an invite code, on an invite-only cloud")
	cmd.Flags().Bool("use", true, "make this the current profile")
	return cmd
}

func apiTokenFlag(cmd *cobra.Command, env Env) (string, bool, error) {
	switch {
	case flagBool(cmd, "token-stdin"):
		v, err := readLine(env.Stdin, "token")
		return v, true, err
	case flagString(cmd, "token") != "":
		return flagString(cmd, "token"), true, nil
	}
	return "", false, nil
}

func bearerReq[T any](msg *T, token string) *connect.Request[T] {
	r := connect.NewRequest(msg)
	r.Header().Set("Authorization", "Bearer "+token)
	return r
}

func passwordLogin(cmd *cobra.Command, env Env, anon *api.Client, user string) (*authv1.SignedIn, error) {
	var err error
	if user == "" {
		if user, err = need(cmd, env, "name", "User", nil); err != nil {
			return nil, err
		}
	}
	pw, err := readPassword(cmd, env)
	if err != nil {
		return nil, err
	}
	in, err := anon.Anonymous().Login(cmd.Context(), connect.NewRequest(&authv1.LoginRequest{Name: user, Password: pw}))
	if err != nil {
		return nil, err
	}
	return in.Msg, nil
}

// readPassword is the password on stdin with --password-stdin, or asked for.
func readPassword(cmd *cobra.Command, env Env) (string, error) {
	switch {
	case flagBool(cmd, "password-stdin"):
		return readLine(env.Stdin, "password")
	case prompting(cmd, env):
		return env.Prompter.Secret("Password", "")
	}
	return "", errors.New("--password-stdin is required")
}

// current is the selected profile, which must be signed in.
func current(cmd *cobra.Command, env Env) (*config.Config, string, config.Profile, *api.Client, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, "", config.Profile{}, nil, err
	}
	name, p, err := resolve(cmd, cfg)
	if err != nil {
		return nil, "", p, nil, err
	}
	if p.Token == "" {
		return nil, "", p, nil, fmt.Errorf("profile %q is not signed in: run `tau login`", name)
	}
	cl, err := profileClient(env, cfg, name, p)
	return cfg, name, p, cl, err
}

func logoutCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "sign out, and forget the profile's token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			name := flagString(cmd, "profile")
			if name == "" {
				name = cfg.Current
			}
			p, ok := cfg.Profiles[name]
			if !ok {
				return fmt.Errorf("no profile %q", name)
			}
			// THE TOKEN IS FORGOTTEN WHATEVER THE CLOUD SAYS: a cloud that
			// cannot be reached must not keep a developer signed in here.
			if p.Token != "" {
				if cl, err := api.New(doors(p), api.Static(p.Token), env.HTTP); err == nil {
					if _, err := cl.Sessions().Logout(cmd.Context(), connect.NewRequest(&authv1.LogoutRequest{RefreshToken: p.Refresh})); err != nil {
						fmt.Fprintf(env.Stderr, "warning: the cloud did not take the sign-out: %v\n", err)
					}
				}
			}
			p.Token, p.Expires, p.Refresh, p.Forges = "", 0, "", nil
			cfg.Profiles[name] = p
			if err := cfg.Save(); err != nil {
				return err
			}
			return emit(cmd, env, map[string]string{"profile": name}, theme(env).Done(fmt.Sprintf("signed out of %q", name)))
		},
	}
}

func whoamiCommand(env Env) *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "who the profile is signed in as",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, name, p, cl, err := current(cmd, env)
			if err != nil {
				return err
			}
			who, err := cl.Sessions().Whoami(cmd.Context(), connect.NewRequest(&authv1.WhoamiRequest{}))
			if err != nil {
				return err
			}
			t := theme(env)
			text := fmt.Sprintf("%s %s on %s\n", t.Title.Render(who.Msg.GetName()), t.Muted.Render("("+roleName(who.Msg.GetRole())+")"), p.Cloud)
			return emit(cmd, env, sessionOut(name, p.Cloud, &authv1.SignedIn{Session: &authv1.Session{User: who.Msg}}), text)
		},
	}
}

func connectionText(env Env, c *authv1.Connection) string {
	t := theme(env)
	exp := "no expiry"
	if c.GetExpiresUnix() != 0 {
		exp = "expires " + time.Unix(c.GetExpiresUnix(), 0).UTC().Format(time.RFC3339)
		if c.GetRefreshable() {
			exp += ", renewable"
		}
	}
	return fmt.Sprintf("  %s %s %s\n", t.Title.Render(c.GetHost()), c.GetLogin(), t.Muted.Render("("+exp+")"))
}

// forgeCommand signs in to a forge as the signed-in user.
func forgeCommand(env Env) *cobra.Command {
	connectCmd := &cobra.Command{
		Use:   "connect <host>",
		Short: "sign in to a forge as yourself, linking it to your user",
		Long: "Signs in to the forge through the cloud's OAuth app there (a browser redirect to this\n" +
			"machine, or --device), or takes a token you paste (--paste). The forge account is linked\n" +
			"to your account, and signs in to it in place of your password. The forge credential is kept\n" +
			"in this profile, and `tau link` acts at the forge with it; the cloud stores none.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, name, _, cl, err := current(cmd, env)
			if err != nil {
				return err
			}
			host := args[0]
			ps, err := cl.Sessions().Providers(cmd.Context(), connect.NewRequest(&authv1.ProvidersRequest{}))
			if err != nil {
				return err
			}
			pr := providerNamed(ps.Msg.GetProviders(), host)
			if pr == nil || pr.GetKind() != authv1.ProviderKind_PROVIDER_KIND_FORGE {
				return fmt.Errorf("this cloud serves no forge %q", host)
			}
			s := signIn{cmd: cmd, env: env, sessions: cl.Sessions()}
			in, err := s.through(host, pr)
			if err != nil {
				return err
			}
			if in.GetForge() == nil {
				return fmt.Errorf("%s signed in but the cloud handed back no forge credential", host)
			}
			setForge(cfg, name, in.GetForge())
			if err := cfg.Save(); err != nil {
				return err
			}
			return emit(cmd, env, in.GetConnection(), theme(env).Done("connected "+host)+connectionText(env, in.GetConnection()))
		},
	}
	addFlowFlags(connectCmd)

	cmd := &cobra.Command{Use: "forge", Short: "connect your git: sign in to a forge as yourself"}
	cmd.AddCommand(connectCmd)
	return cmd
}
