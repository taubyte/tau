package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
	"github.com/taubyte/tau/pkg/ratelimit"
	auth "github.com/taubyte/tau/services/auth/client"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	vault "github.com/taubyte/tau/services/vault/client"
)

// The role each kind of call needs on the project.
const (
	toSee               = auth.Viewer
	toKeepSecrets       = auth.Contributor
	toClaimDomain       = auth.Admin
	toUploadCertificate = auth.Admin
)

const (
	bearerPrefix = "Bearer "

	// maxIDLength bounds an id a caller chooses before it leaves this process.
	maxIDLength = 128

	// maxSecretValue bounds a secret's value: a secret is a credential, and a
	// certificate chain with its key fits several times over.
	maxSecretValue = 64 << 10

	// maxCertificate bounds an uploaded certificate's chain and key together: a long
	// chain of RSA certificates fits.
	maxCertificate = 64 << 10

	// maxCallers bounds the per-credential limiter, keyed by a digest of a string a
	// stranger chooses.
	maxCallers = 1024

	doorHeaders = "Authorization, Content-Type, Connect-Protocol-Version, Connect-Timeout-Ms"
)

// door admits each call, verifies its caller and their role on the project, and
// forwards it.
type door struct {
	cfg     Config
	reach   reached
	node    *ratelimit.Buckets
	callers *ratelimit.Buckets
}

func newDoor(cfg Config, r reached, h service.Host) *door {
	return &door{cfg: cfg, reach: r, node: ratelimit.NewBuckets(h.Now, 1), callers: ratelimit.NewBuckets(h.Now, maxCallers)}
}

func (d *door) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(controlv1connect.NewSecretServiceHandler(secrets{d}, codec.Option(), connect.WithReadMaxBytes(maxSecretValue+maxIDLength*4)))
	mux.Handle(controlv1connect.NewDeploymentServiceHandler(deployments{d}, codec.Option()))
	mux.Handle(controlv1connect.NewDomainServiceHandler(domains{d}, codec.Option()))
	mux.Handle(controlv1connect.NewCertificateServiceHandler(certificates{d}, codec.Option(), connect.WithReadMaxBytes(maxCertificate+maxIDLength*2)))
	return cors{origins: d.cfg.Origins, next: mux}
}

// admit is a call the caller may make on project at want. The checks that cost
// nothing come first, then the caller's limit before the node's, so a caller past
// its own limit spends none of what the node shares; auth is asked last. Every
// denial is the same not found, so no call tells a stranger which projects exist.
func (d *door) admit(ctx context.Context, h http.Header, want auth.Role, project string, ids ...string) error {
	token, ok := strings.CutPrefix(h.Get("Authorization"), bearerPrefix)
	if !ok || strings.TrimSpace(token) == "" {
		return unauthorized()
	}
	if !bounded(project) || slices.ContainsFunc(ids, unbounded) {
		return denied()
	}
	if !d.callers.Allow(digest(token), d.cfg.CallerRate.PerMinute, d.cfg.CallerRate.Burst) || !d.node.Allow("", d.cfg.NodeRate.PerMinute, d.cfg.NodeRate.Burst) {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("too many requests"))
	}
	user, err := d.reach.callers.Caller(ctx, token)
	switch {
	case connect.CodeOf(err) == connect.CodeUnauthenticated:
		return unauthorized()
	case err != nil:
		return forwarded("verifying a caller", err)
	case user == "":
		return unauthorized()
	}
	role, err := d.reach.roles.Role(ctx, project, user)
	if err != nil {
		return forwarded("reading a role", err)
	}
	if role < want {
		return denied()
	}
	return nil
}

// bounded reports whether id is one a caller may name.
func bounded(id string) bool { return id != "" && len(id) <= maxIDLength }

func unbounded(id string) bool { return !bounded(id) }

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// call bounds one call out of this process.
func (d *door) call(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, d.cfg.CallTimeout)
}

func unauthorized() error {
	return connect.NewError(connect.CodeUnauthenticated, errors.New("unauthorized"))
}

func denied() error { return connect.NewError(connect.CodeNotFound, errors.New("not found")) }

// forwarded is a failure of a service control forwarded to, as control answers it:
// its code, never its words, which may name the cloud's nodes.
func forwarded(what string, err error) error {
	switch {
	case errors.Is(err, service.ErrNoneRuns), errors.Is(err, vault.ErrUnreachable), errors.Is(err, cm.ErrNoPeers):
		return outOfReach(what, err)
	case errors.Is(err, manifests.ErrNotPublished), errors.Is(err, cm.ErrNotAssigned), errors.Is(err, cm.ErrNotKept):
		return denied()
	case errors.Is(err, cm.ErrBadClaim), errors.Is(err, cm.ErrBadDeployment):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("bad request"))
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("upstream timeout"))
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("canceled"))
	}
	switch connect.CodeOf(err) {
	case connect.CodeNotFound, connect.CodePermissionDenied:
		return denied()
	case connect.CodeInvalidArgument:
		return connect.NewError(connect.CodeInvalidArgument, errors.New("bad request"))
	case connect.CodeFailedPrecondition:
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("conflict"))
	case connect.CodeUnavailable, connect.CodeResourceExhausted:
		return outOfReach(what, err)
	case connect.CodeDeadlineExceeded:
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("upstream timeout"))
	case connect.CodeCanceled:
		return connect.NewError(connect.CodeCanceled, errors.New("canceled"))
	}
	log.Warnf("%s: %v", what, err)
	return connect.NewError(connect.CodeInternal, errors.New("upstream failure"))
}

func outOfReach(what string, err error) error {
	log.Warnf("%s: %v", what, err)
	return connect.NewError(connect.CodeUnavailable, errors.New("a service this call needs is out of reach"))
}

// cors lets the cloud's consoles call control from a browser. A call from any other
// origin is served without the headers, so the browser refuses its answer.
type cors struct {
	origins []string
	next    http.Handler
}

func (c cors) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
