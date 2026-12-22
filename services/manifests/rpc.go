package manifests

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/proto/codec"
	manifestsv1 "github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1/manifestsv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/services/manifests/client"
)

// rpc.go is the whole wire surface: three calls, each one line of work and one
// line of error mapping.
//
// NO HANDLER VALIDATES ANYTHING. Names, empty objects, revisions and content
// addresses are all pkg/manifests' rules, checked there once. A check repeated
// here would be a second opinion, and the day the two disagreed the answer
// would depend on which door the request came through.

// mount is the one handler rpc.Listen serves.
func (s *server) mount() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(manifestsv1connect.NewManifestsServiceHandler(&handler{s}, codec.Option()))
	return mux
}

type handler struct{ s *server }

var _ manifestsv1connect.ManifestsServiceHandler = (*handler)(nil)

// Publish stores a compiled project and points an environment at it.
//
// Authorization is not here: any peer that reaches this service can move any
// pointer. Being a peer of the swarm is the boundary, enforced by the cloud CA's
// certificate in the libp2p handshake.
func (h *handler) Publish(ctx context.Context, req *connect.Request[manifestsv1.PublishRequest]) (*connect.Response[manifestsv1.PublishResponse], error) {
	id, err := h.s.reg.Publish(ctx, client.Publication{
		Project:     req.Msg.GetProject(),
		Environment: req.Msg.GetEnvironment(),
		Revision:    req.Msg.GetRevision(),
		Compiled:    req.Msg.GetCompiled(),
		Hosts:       req.Msg.GetHosts(),
		Views:       viewsFromWire(req.Msg.GetCut(), req.Msg.GetViews()),
	})
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&manifestsv1.PublishResponse{Object: string(id)}), nil
}

// Resolve answers which object an environment runs. This is the read on the
// request path, and it returns the pointer rather than the object for the
// reason the schema gives: the pointer is the part that changes.
func (h *handler) Resolve(ctx context.Context, req *connect.Request[manifestsv1.ResolveRequest]) (*connect.Response[manifestsv1.Pointer], error) {
	p, bound, err := boundRead(h.s, req.Header(), func(r *State) (client.Pointer, error) {
		return r.Resolve(ctx, req.Msg.GetProject(), req.Msg.GetEnvironment())
	})
	if err != nil {
		return nil, protocolcache.Marked(wire(err), bound)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(&manifestsv1.Pointer{Object: string(p.Object), Revision: p.Revision, Hosts: p.Hosts}), bound), nil
}

// Object is one compiled project by its content address. A caller makes this
// call once per id and never again.
func (h *handler) Object(ctx context.Context, req *connect.Request[manifestsv1.ObjectRequest]) (*connect.Response[manifestsv1.CompiledProject], error) {
	compiled, err := h.s.reg.Object(ctx, client.ObjectID(req.Msg.GetObject()))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&manifestsv1.CompiledProject{Compiled: compiled}), nil
}

// ResolveHost says whose environment answers on a name — the first thing a
// gateway does with a request.
func (h *handler) Environments(ctx context.Context, req *connect.Request[manifestsv1.ProjectRequest]) (*connect.Response[manifestsv1.Deployments], error) {
	environments, err := h.s.reg.Environments(ctx, req.Msg.GetProject())
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&manifestsv1.Deployments{Environments: environments}), nil
}

func (h *handler) ResolveHost(ctx context.Context, req *connect.Request[manifestsv1.HostRequest]) (*connect.Response[manifestsv1.HostAnswer], error) {
	answer, bound, err := boundRead(h.s, req.Header(), func(r *State) (*manifestsv1.HostAnswer, error) {
		project, environment, err := r.ResolveHost(ctx, req.Msg.GetFqdn())
		return &manifestsv1.HostAnswer{Project: project, Environment: environment}, err
	})
	if err != nil {
		return nil, protocolcache.Marked(wire(err), bound)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(answer), bound), nil
}

// viewsFromWire keeps the one distinction a repeated field cannot: nil is a revision
// published whole, and an empty list one cut for no destination.
func viewsFromWire(cut bool, in []*manifestsv1.View) []client.View {
	if !cut {
		return nil
	}
	out := make([]client.View, 0, len(in))
	for _, v := range in {
		out = append(out, client.View{Destination: v.GetDestination(), Compiled: v.GetCompiled(), Hosts: v.GetHosts()})
	}
	return out
}

func viewPointer(p client.ViewPointer) *manifestsv1.ViewPointer {
	return &manifestsv1.ViewPointer{Object: string(p.Object), Revision: p.Revision, Manifest: string(p.Manifest), Hosts: p.Hosts}
}

// ResolveView answers which object a destination holds of a deployment.
func (h *handler) ResolveView(ctx context.Context, req *connect.Request[manifestsv1.ViewRequest]) (*connect.Response[manifestsv1.ViewPointer], error) {
	p, bound, err := boundRead(h.s, req.Header(), func(r *State) (client.ViewPointer, error) {
		return r.ResolveView(ctx, req.Msg.GetProject(), req.Msg.GetEnvironment(), req.Msg.GetDestination())
	})
	if err != nil {
		return nil, protocolcache.Marked(wire(err), bound)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(viewPointer(p)), bound), nil
}

// PublishArtifact points a resource of a deployment at a build of it.
func (h *handler) PublishArtifact(ctx context.Context, req *connect.Request[manifestsv1.Artifact]) (*connect.Response[manifestsv1.PublishArtifactResponse], error) {
	err := h.s.reg.PublishArtifact(ctx, client.Artifact{
		Project: req.Msg.GetProject(), Environment: req.Msg.GetEnvironment(), Resource: req.Msg.GetResource(),
		Commit: req.Msg.GetCommit(), Cid: req.Msg.GetCid(),
	})
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&manifestsv1.PublishArtifactResponse{}), nil
}

// ResolveArtifact is the build a resource of a deployment runs.
func (h *handler) ResolveArtifact(ctx context.Context, req *connect.Request[manifestsv1.ArtifactRequest]) (*connect.Response[manifestsv1.Artifact], error) {
	a, bound, err := boundRead(h.s, req.Header(), func(r *State) (client.Artifact, error) {
		return r.ResolveArtifact(ctx, req.Msg.GetProject(), req.Msg.GetEnvironment(), req.Msg.GetResource())
	})
	if err != nil {
		return nil, protocolcache.Marked(wire(err), bound)
	}
	return protocolcache.MarkedResponse(connect.NewResponse(&manifestsv1.Artifact{
		Project: a.Project, Environment: a.Environment, Resource: a.Resource, Commit: a.Commit, Cid: a.Cid,
	}), bound), nil
}

// Watch is a reader's session over the answers it caches.
func (h *handler) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	return h.s.watches.Watch(ctx, stream)
}

// Forget releases entries a reader no longer caches.
func (h *handler) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(h.s.watches.Forget(req.Msg)), nil
}

// Assigned is every deployment a destination holds a view of now.
func (h *handler) Assigned(ctx context.Context, req *connect.Request[manifestsv1.DestinationRequest]) (*connect.Response[manifestsv1.Assignments], error) {
	as, bound, err := boundRead(h.s, req.Header(), func(r *State) ([]client.Assignment, error) {
		return r.Assigned(ctx, req.Msg.GetDestination())
	})
	if err != nil {
		return nil, protocolcache.Marked(wire(err), bound)
	}
	out := &manifestsv1.Assignments{}
	for _, a := range as {
		out.Assignments = append(out.Assignments, &manifestsv1.Assignment{Project: a.Project, Environment: a.Environment, View: viewPointer(a.View)})
	}
	return protocolcache.MarkedResponse(connect.NewResponse(out), bound), nil
}

// wire is the one code table: every connect.NewError in this package goes
// through it, so the mapping from a manifests node failure to a wire status is
// decided once.
//
// THE DEFAULT IS Unavailable AND NOT Internal. Every error pkg/manifests can
// produce that is not named below came out of the store, and a store failure is
// the caller's cue to retry somewhere else — Internal says "stop, this request
// is broken", which for a replicated manifests is the wrong instruction.
func wire(err error) error {
	switch {
	case errors.Is(err, client.ErrNoProject),
		errors.Is(err, client.ErrNoEnvironment),
		errors.Is(err, client.ErrEmptyObject),
		errors.Is(err, client.ErrNoDestination),
		errors.Is(err, client.ErrNoResource),
		errors.Is(err, client.ErrNoBuild),
		errors.Is(err, client.ErrSeparator):
		return connect.NewError(connect.CodeInvalidArgument, err)

	case errors.Is(err, client.ErrNotPublished),
		errors.Is(err, client.ErrNoObject),
		errors.Is(err, client.ErrNoView),
		errors.Is(err, client.ErrNoHost),
		errors.Is(err, client.ErrNotBuilt):
		return connect.NewError(connect.CodeNotFound, err)

	// A name another project holds is a well-formed publish the state refuses,
	// and a retry with the same name will never succeed — which is exactly what
	// AlreadyExists says and FailedPrecondition does not.
	case errors.Is(err, client.ErrHostClaimed):
		return connect.NewError(connect.CodeAlreadyExists, err)

	// A revision that does not move forward is a well-formed request the
	// state refuses, which is exactly FailedPrecondition — and crucially not
	// InvalidArgument, because a retry with a higher revision succeeds.
	case errors.Is(err, client.ErrStaleRevision):
		return connect.NewError(connect.CodeFailedPrecondition, err)

	// A pointer row that is present and unreadable is data loss, and saying so
	// is the whole reason pkg/manifests does not report it as "not published".
	case errors.Is(err, client.ErrMalformedPointer):
		return connect.NewError(connect.CodeDataLoss, err)

	default:
		return connect.NewError(connect.CodeUnavailable, err)
	}
}

// Manifest is a deployment's current revision and every destination it lists.
func (h *handler) Manifest(ctx context.Context, req *connect.Request[manifestsv1.ResolveRequest]) (*connect.Response[manifestsv1.DeploymentManifest], error) {
	m, id, err := h.s.reg.Manifest(ctx, req.Msg.GetProject(), req.Msg.GetEnvironment())
	if err != nil {
		return nil, wire(err)
	}
	out := &manifestsv1.DeploymentManifest{
		Project: m.Project, Environment: m.Environment, Revision: m.Revision,
		Object: string(m.Object), Whole: m.Whole, Views: map[string]string{}, Id: string(id),
	}
	for d, v := range m.Views {
		out.Views[d] = string(v)
	}
	if len(m.Hosts) > 0 {
		out.Hosts = map[string]*manifestsv1.HostNames{}
		for d, h := range m.Hosts {
			out.Hosts[d] = &manifestsv1.HostNames{Names: h}
		}
	}
	return connect.NewResponse(out), nil
}
