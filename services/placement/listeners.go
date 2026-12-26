package placement

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service"
	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// A proxy listens for what placement has it carry: each proxy resource of the
// deployments placed in this region, on the first of its candidates at first and on
// more as each one carrying it passes the policy's load. A proxy reports a socket by
// the host a client looks it up by, so a proxy resource is placed under its host.
//
// Which proxy resources there are is the manifests', not a row of placement's
// database: placement reads them through its manifests reader, which is told when
// they change, and tells the proxies reading it in turn.

// deployedKey is what an answer about the region's proxy resources is read from.
const deployedKey = "deployed/" + service.Proxy

// listener is one proxy resource of the region, and the host it is placed under.
type listener struct {
	project, environment string
	scope                []string
	name, host           string
}

func (l listener) key() string {
	return strings.Join(append(append([]string{l.project, l.environment}, l.scope...), l.name), "/")
}

// proxies is every proxy resource of the deployments placed in this region that
// answers on a name, sorted. A deployment no longer placed here is left out; any
// other failure is the answer.
func (srv *server) proxies(ctx context.Context) ([]listener, error) {
	assigned, err := srv.views.Assigned(ctx)
	if err != nil {
		return nil, err
	}
	var out []listener
	seen := map[string]bool{}
	for _, a := range assigned {
		p, at, err := srv.projects.At(ctx, manifests.Deployment{Project: a.Project, Environment: a.Environment})
		switch {
		case errors.Is(err, manifests.ErrNotPublished), errors.Is(err, manifests.ErrNoView):
			continue
		case err != nil:
			return nil, err
		}
		for _, h := range p.Hosts() {
			l := listener{project: a.Project, environment: a.Environment, scope: h.Scope, name: h.Name, host: h.Among(at.Hosts, srv.cloud)}
			if h.Kind != specs.KindProxy || l.host == "" || seen[l.key()] {
				continue
			}
			seen[l.key()] = true
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out, nil
}

// relayed is told what placement read of the manifests changed, and tells the
// proxies whose answers were read from it.
type relayed struct{ watches *protocolcache.Server }

func (r relayed) Changed() { r.watches.Changed(deployedKey) }

// carried is whether peer is one of the first n nodes of cs: those to use.
func carried(cs []candidate, n int, peer string) bool {
	var use []string
	for _, c := range cs {
		if len(use) == n {
			break
		}
		if !slices.Contains(use, c.peer) {
			use = append(use, c.peer)
		}
	}
	return slices.Contains(use, peer)
}

// Listeners is query: the proxy resources the calling proxy carries, bound to what
// they were read from, the region's proxy resources among it.
func (h handler) Listeners(ctx context.Context, req *connect.Request[placementv1.ListenersRequest]) (*connect.Response[placementv1.ListenersResponse], error) {
	if err := h.srv.closing(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	from, err := h.srv.from(ctx, req.Header())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	pol := h.srv.policy(ctx)
	read := func() (*placementv1.ListenersResponse, protocolcache.Depends, error) {
		var d protocolcache.Depends
		d.Read(deployedKey)
		ls, err := h.srv.proxies(ctx)
		if err != nil {
			return nil, d, err
		}
		out := &placementv1.ListenersResponse{}
		for _, l := range ls {
			cs, err := h.srv.store.advise(ctx, service.Proxy, l.host, pol.candidates, pol, &d)
			if err != nil {
				return nil, d, err
			}
			if carried(cs, pol.carriers(cs, unbounded), from.String()) {
				out.Listeners = append(out.Listeners, &placementv1.Listener{Project: l.project, Environment: l.environment, Scope: l.scope, Name: l.name})
			}
		}
		return out, d, nil
	}
	res, bound, err := protocolcache.Bound(h.srv.watches, req.Header(), read)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(res), bound), nil
}
