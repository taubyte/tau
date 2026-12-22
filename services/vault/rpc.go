package vault

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	vaultv1 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1/vaultv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

func (srv *server) mount() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(vaultv1connect.NewVaultServiceHandler(&vaultHandler{srv}, codec.Option()))
	return mux
}

// vaultHandler is the vault's surface. Its unary methods have the generated
// client's signatures, so a client on this node calls them directly.
type vaultHandler struct{ srv *server }

var _ vaultv1connect.VaultServiceHandler = (*vaultHandler)(nil)

// ErrInvalidRef is a reference whose project, environment or name is empty or
// holds '/'.
var ErrInvalidRef = errors.New("vault: a secret is named by a project, an environment and a name, none empty or holding '/'")

func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.Contains(s, "/")
}

func validScope(project, environment string) error {
	if !validSegment(project) || !validSegment(environment) {
		return ErrInvalidRef
	}
	return nil
}

func validRef(ref *vaultv1.Ref) error {
	if err := validScope(ref.GetProject(), ref.GetEnvironment()); err != nil {
		return err
	}
	if !validSegment(ref.GetName()) {
		return ErrInvalidRef
	}
	return nil
}

// keyOf is the key a project environment's secrets are sealed under: one per
// environment.
func keyOf(ref *vaultv1.Ref) string { return ref.GetProject() + "/" + ref.GetEnvironment() }

func (h *vaultHandler) Set(ctx context.Context, req *connect.Request[vaultv1.SetRequest]) (*connect.Response[vaultv1.Empty], error) {
	if err := h.srv.closing(); err != nil {
		return nil, wire(err)
	}
	ref := req.Msg.GetRef()
	if err := validRef(ref); err != nil {
		return nil, wire(err)
	}
	err := h.srv.secrets.Set(ctx, keyOf(ref), refKey(ref), req.Msg.GetValue())
	audit(ctx, "set", refKey(ref), err)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&vaultv1.Empty{}), nil
}

// Get answers a secret's value. Sent with a session and an entry, it binds the answer
// to the secret's entries.
func (h *vaultHandler) Get(ctx context.Context, req *connect.Request[vaultv1.Ref]) (*connect.Response[vaultv1.Secret], error) {
	ref := req.Msg
	if err := validRef(ref); err != nil {
		return nil, wire(err)
	}
	value, bound, err := protocolcache.Bound(h.srv.watches, req.Header(), func() ([]byte, protocolcache.Depends, error) {
		v, err := h.srv.secrets.Get(ctx, refKey(ref))
		return v, dependsOn(ref), err
	})
	audit(ctx, "get", refKey(ref), err)
	switch {
	case errors.Is(err, keyring.ErrNotFound):
	case err != nil:
		return nil, wire(err)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(&vaultv1.Secret{Found: err == nil, Value: value}), bound), nil
}

func (h *vaultHandler) List(ctx context.Context, req *connect.Request[vaultv1.Scope]) (*connect.Response[vaultv1.Names], error) {
	if err := validScope(req.Msg.GetProject(), req.Msg.GetEnvironment()); err != nil {
		return nil, wire(err)
	}
	prefix := req.Msg.GetProject() + "/" + req.Msg.GetEnvironment() + "/"
	all, err := h.srv.secrets.List(ctx, prefix)
	if err != nil {
		return nil, wire(err)
	}
	names := make([]string, 0, len(all))
	for _, n := range all {
		if name := strings.TrimPrefix(n, prefix); !strings.Contains(name, "/") {
			names = append(names, name)
		}
	}
	return connect.NewResponse(&vaultv1.Names{Names: names}), nil
}

func (h *vaultHandler) Delete(ctx context.Context, req *connect.Request[vaultv1.Ref]) (*connect.Response[vaultv1.Empty], error) {
	if err := h.srv.closing(); err != nil {
		return nil, wire(err)
	}
	if err := validRef(req.Msg); err != nil {
		return nil, wire(err)
	}
	err := h.srv.secrets.Delete(ctx, refKey(req.Msg))
	audit(ctx, "delete", refKey(req.Msg), err)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&vaultv1.Empty{}), nil
}

// Watch is a reader's session over the secrets it caches.
func (h *vaultHandler) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	if err := h.srv.closing(); err != nil {
		return wire(err)
	}
	return h.srv.watches.Watch(ctx, stream)
}

// Forget releases entries a reader no longer caches.
func (h *vaultHandler) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(h.srv.watches.Forget(req.Msg)), nil
}

// wire carries the vault's refusals across the transport.
func wire(err error) error {
	switch {
	case errors.Is(err, ErrInvalidRef), errors.Is(err, keyring.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	default:
		return connect.NewError(connect.CodeUnavailable, err)
	}
}

var auditLog = logging.Logger("tau.vault.audit")

// audit writes one line per read or write of a secret, naming the caller the
// transport authenticated; a call in this process is "local".
func audit(ctx context.Context, verb, name string, err error) {
	caller := "local"
	if id, perr := rpc.RemotePeer(ctx); perr == nil {
		caller = id.String()
	}
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		auditLog.Infof("caller=%s verb=%s secret=%q outcome=failed error=%q", caller, verb, name, err)
		return
	}
	auditLog.Infof("caller=%s verb=%s secret=%q outcome=ok", caller, verb, name)
}
