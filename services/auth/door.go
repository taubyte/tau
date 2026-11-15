package auth

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"slices"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// door.go is auth's door (D47): a client signs up, signs in, manages the cloud's
// users, keeps its git host tokens, and works with orgs, spaces and projects here. auth attaches it to its
// node's HTTP, which routes auth.tau.<cloud> to it (D108, D111); auth binds no port
// of its own. Other tau services keep reaching auth over p2p, and what only they
// call (verifying a token, the database's sync, the old project table) is not
// served here.
//
// A browser on one of the console's origins may call it: an origin matches one of
// the redirects' exactly. The token travels only in the Authorization header,
// never in a cookie, so credentials are never allowed.

var _ service.Public = (*Service)(nil)

const doorHeaders = "Authorization, Content-Type, Connect-Protocol-Version, Connect-Timeout-Ms"

// Public is what auth serves a client over HTTP, built at Start.
func (s *Service) Public() http.Handler { return s.door }

// Certificate is what a handshake for auth.tau.<cloud> is answered with.
func (s *Service) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.named.Certificate(hello)
}

// public builds the door.
func (s *Service) public() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(authv1connect.NewSessionServiceHandler(&sessionHandler{s}, codec.Option()))
	mux.Handle(authv1connect.NewUserServiceHandler(&userHandler{s}, codec.Option()))
	mux.Handle(authv1connect.NewGitTokenServiceHandler(gitTokenHandler{s}, codec.Option()))
	if s.orgServer != nil {
		s.orgServer.Mount(mux)
	}
	return corsHandler{origins: origins(s.cfg.Redirects), next: mux}
}

// origins are the console's origins, one per redirect it signs in through.
func origins(redirects []string) []string {
	var out []string
	for _, r := range redirects {
		u, err := url.Parse(r)
		if err != nil || u.Host == "" {
			continue
		}
		if o := u.Scheme + "://" + u.Host; !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out
}

type corsHandler struct {
	origins []string
	next    http.Handler
}

func (c corsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if origin == "" || !slices.Contains(c.origins, origin) {
		c.next.ServeHTTP(w, r)
		return
	}
	h := w.Header()
	h.Add("Vary", "Origin")
	h.Set("Access-Control-Allow-Origin", origin)
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		h.Set("Access-Control-Allow-Methods", "POST")
		h.Set("Access-Control-Allow-Headers", doorHeaders)
		h.Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	c.next.ServeHTTP(w, r)
}
