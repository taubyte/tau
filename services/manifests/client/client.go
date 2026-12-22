// Package client is how other services reach manifests: its client, its readers,
// and the names, types and errors its answers carry.
package client

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/protocolcache"

	"github.com/taubyte/tau/pkg/proto/codec"
	manifestsv1 "github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1/manifestsv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
)

// client.go is the other side of rpc.go, and it exists so that a consumer can
// hold ONE interface whether manifests is on this node or another.
//
// THE ERRORS COME BACK AS THE SAME SENTINELS. A caller does
// `errors.Is(err, manifests.ErrNotPublished)` and it is true whether the answer
// came from a map in this process or from a status code across a stream.
// Without that, every consumer would carry two error paths for one question and
// would get the remote one wrong, because a status code is easy to ignore.
//
// It is the exact inverse of rpc.go's `wire`, and the pair is the reason a
// worker can be composed against a local *State in a unit test
// and against a Client in production with no second code path.

// Client is manifests as a client on a node reaches it: wherever the node's
// discovery finds it, the node itself first when it runs manifests.
type Client struct{ node taupeer.Node }

// New is manifests as a client on n reaches it.
func New(n taupeer.Node) *Client { return &Client{node: n} }

// At is the manifests node at id.
func (c *Client) At(id libp2ppeer.ID) (*Remote, error) { return dial(c.node.Host(), id) }

// Table is manifests' table, each call made on the node discovery names first.
func (c *Client) Table() *Reached {
	return &Reached{reach: service.Reach(c.node, Protocol, dialTable)}
}

// Views is manifests read in region through what this node keeps, within
// ViewsLimits. A cloud with no regions is read as schema.DefaultRegion, the one
// destination of a build with none.
func (c *Client) Views(region string) *Views { return c.ViewsWithin(region, ViewsLimits) }

// ViewsWithin is Views keeping its answers within kl.
func (c *Client) ViewsWithin(region string, kl protocolcache.CacheLimits) *Views {
	return newViews(c.node, region, kl)
}

// Remote calls the manifests node on one peer, and holds a reader's sessions there.
type Remote struct {
	conn *rpc.Client
	svc  manifestsv1connect.ManifestsServiceClient
}

// dial prepares calls to manifests on p. Nothing is dialled until the first call,
// and that call's context governs the dial.
func dial(h host.Host, p libp2ppeer.ID) (*Remote, error) {
	conn, err := rpc.NewClient(h, p, Protocol)
	if err != nil {
		return nil, fmt.Errorf("manifests: dialling %s: %w", p, err)
	}
	return &Remote{conn: conn, svc: manifestsv1connect.NewManifestsServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// Close releases the stream. Calls after it fail.
func (c *Remote) Close() error {
	c.conn.Close()
	return nil
}

func (c *Remote) Publish(ctx context.Context, p Publication) (ObjectID, error) {
	res, err := c.svc.Publish(ctx, connect.NewRequest(&manifestsv1.PublishRequest{
		Project: p.Project, Environment: p.Environment, Revision: p.Revision,
		Compiled: p.Compiled, Hosts: p.Hosts,
		Views: viewsToWire(p.Views), Cut: p.Views != nil,
	}))
	if err != nil {
		return "", unwire(err)
	}
	return ObjectID(res.Msg.GetObject()), nil
}

func (c *Remote) Resolve(ctx context.Context, project, environment string) (Pointer, error) {
	res, err := c.svc.Resolve(ctx, connect.NewRequest(&manifestsv1.ResolveRequest{
		Project: project, Environment: environment,
	}))
	if err != nil {
		return Pointer{}, unwire(err)
	}
	return Pointer{
		Object:   ObjectID(res.Msg.GetObject()),
		Revision: res.Msg.GetRevision(),
		Hosts:    res.Msg.GetHosts(),
	}, nil
}

// Watch opens a reader's session on this manifests.
func (c *Remote) Watch(ctx context.Context) (protocolcache.Stream, error) {
	return c.svc.Watch(ctx, connect.NewRequest(&protocolcachev1.WatchRequest{}))
}

// Forget releases entries this reader no longer caches on session.
func (c *Remote) Forget(ctx context.Context, session string, entries []uint64) error {
	_, err := c.svc.Forget(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: session, Entries: entries}))
	return err
}

// hostAnswer is whose environment answers on a name.
type hostAnswer struct{ project, environment string }

func (c *Remote) resolveHostAs(ctx context.Context, fqdn string, b protocolcache.Bind) (hostAnswer, bool, error) {
	req := connect.NewRequest(&manifestsv1.HostRequest{Fqdn: fqdn})
	b.On(req.Header())
	res, err := c.svc.ResolveHost(ctx, req)
	if err != nil {
		return hostAnswer{}, protocolcache.WasBound(nil, err), unwire(err)
	}
	return hostAnswer{project: res.Msg.GetProject(), environment: res.Msg.GetEnvironment()}, protocolcache.WasBound(res.Header(), nil), nil
}

func (c *Remote) resolveViewAs(ctx context.Context, project, environment, destination string, b protocolcache.Bind) (ViewPointer, bool, error) {
	req := connect.NewRequest(&manifestsv1.ViewRequest{Project: project, Environment: environment, Destination: destination})
	b.On(req.Header())
	res, err := c.svc.ResolveView(ctx, req)
	if err != nil {
		return ViewPointer{}, protocolcache.WasBound(nil, err), unwire(err)
	}
	return viewFromWire(res.Msg), protocolcache.WasBound(res.Header(), nil), nil
}

// ResolveHost says whose environment answers on a name.
// Environments is which deployments a project has, sorted.
func (c *Remote) Environments(ctx context.Context, project string) ([]string, error) {
	res, err := c.svc.Environments(ctx, connect.NewRequest(&manifestsv1.ProjectRequest{Project: project}))
	if err != nil {
		return nil, unwire(err)
	}
	return res.Msg.GetEnvironments(), nil
}

func (c *Remote) ResolveHost(ctx context.Context, fqdn string) (project, environment string, err error) {
	a, _, err := c.resolveHostAs(ctx, fqdn, protocolcache.Bind{})
	return a.project, a.environment, err
}

func (c *Remote) Object(ctx context.Context, id ObjectID) ([]byte, error) {
	res, err := c.svc.Object(ctx, connect.NewRequest(&manifestsv1.ObjectRequest{Object: string(id)}))
	if err != nil {
		return nil, unwire(err)
	}
	return res.Msg.GetCompiled(), nil
}

// unwire turns a status back into the sentinel the local manifests would have
// returned.
//
// IT MATCHES ON THE MESSAGE AS WELL AS THE CODE, because two sentinels share a
// code: NotFound is both "this environment has nothing published" and "there is
// no such object", and they are different answers — the first says deploy, the
// second says the store lost an object a pointer still names.
func viewsToWire(in []View) []*manifestsv1.View {
	out := make([]*manifestsv1.View, 0, len(in))
	for _, v := range in {
		out = append(out, &manifestsv1.View{Destination: v.Destination, Compiled: v.Compiled, Hosts: v.Hosts})
	}
	return out
}

func viewFromWire(p *manifestsv1.ViewPointer) ViewPointer {
	return ViewPointer{
		Object:   ObjectID(p.GetObject()),
		Revision: p.GetRevision(),
		Manifest: ObjectID(p.GetManifest()),
		Hosts:    p.GetHosts(),
	}
}

// ResolveView is which object a destination holds of a deployment.
func (c *Remote) ResolveView(ctx context.Context, project, environment, destination string) (ViewPointer, error) {
	p, _, err := c.resolveViewAs(ctx, project, environment, destination, protocolcache.Bind{})
	return p, err
}

// PublishArtifact points a resource of a deployment at a build of it.
func (c *Remote) PublishArtifact(ctx context.Context, a Artifact) error {
	_, err := c.svc.PublishArtifact(ctx, connect.NewRequest(&manifestsv1.Artifact{
		Project: a.Project, Environment: a.Environment, Resource: a.Resource, Commit: a.Commit, Cid: a.Cid,
	}))
	return unwire(err)
}

// ResolveArtifact is the build a resource of a deployment runs.
func (c *Remote) ResolveArtifact(ctx context.Context, project, environment, resource string) (Artifact, error) {
	a, _, err := c.resolveArtifactAs(ctx, project, environment, resource, protocolcache.Bind{})
	return a, err
}

func (c *Remote) resolveArtifactAs(ctx context.Context, project, environment, resource string, b protocolcache.Bind) (Artifact, bool, error) {
	req := connect.NewRequest(&manifestsv1.ArtifactRequest{Project: project, Environment: environment, Resource: resource})
	b.On(req.Header())
	res, err := c.svc.ResolveArtifact(ctx, req)
	if err != nil {
		return Artifact{}, protocolcache.WasBound(nil, err), unwire(err)
	}
	return Artifact{
		Project: res.Msg.GetProject(), Environment: res.Msg.GetEnvironment(), Resource: res.Msg.GetResource(),
		Commit: res.Msg.GetCommit(), Cid: res.Msg.GetCid(),
	}, protocolcache.WasBound(res.Header(), nil), nil
}

// Assigned is every deployment a destination holds a view of now.
func (c *Remote) Assigned(ctx context.Context, destination string) ([]Assignment, error) {
	as, _, err := c.assignedAs(ctx, destination, protocolcache.Bind{})
	return as, err
}

func (c *Remote) assignedAs(ctx context.Context, destination string, b protocolcache.Bind) ([]Assignment, bool, error) {
	req := connect.NewRequest(&manifestsv1.DestinationRequest{Destination: destination})
	b.On(req.Header())
	res, err := c.svc.Assigned(ctx, req)
	if err != nil {
		return nil, protocolcache.WasBound(nil, err), unwire(err)
	}
	var out []Assignment
	for _, a := range res.Msg.GetAssignments() {
		out = append(out, Assignment{Project: a.GetProject(), Environment: a.GetEnvironment(), View: viewFromWire(a.GetView())})
	}
	return out, protocolcache.WasBound(res.Header(), nil), nil
}

func unwire(err error) error {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return err
	}

	switch cerr.Code() {
	case connect.CodeNotFound:
		if sentinel := matching(cerr.Message(),
			ErrNotPublished, ErrNoObject, ErrNoHost, ErrNoView, ErrNotBuilt); sentinel != nil {
			return fmt.Errorf("%w: %s", sentinel, cerr.Message())
		}
	case connect.CodeAlreadyExists:
		return fmt.Errorf("%w: %s", ErrHostClaimed, cerr.Message())
	case connect.CodeFailedPrecondition:
		return fmt.Errorf("%w: %s", ErrStaleRevision, cerr.Message())
	case connect.CodeDataLoss:
		return fmt.Errorf("%w: %s", ErrMalformedPointer, cerr.Message())
	case connect.CodeInvalidArgument:
		if sentinel := matching(cerr.Message(),
			ErrNoProject, ErrNoEnvironment,
			ErrEmptyObject, ErrSeparator, ErrNoDestination,
			ErrNoResource, ErrNoBuild); sentinel != nil {
			return fmt.Errorf("%w: %s", sentinel, cerr.Message())
		}
	}
	return err
}

// matching finds which sentinel a status message was built from. The wire
// carries the message the server produced, and every sentinel's text is in it
// because rpc.go wraps rather than replaces.
func matching(message string, candidates ...error) error {
	for _, c := range candidates {
		if strings.HasPrefix(message, c.Error()) {
			return c
		}
	}
	return nil
}

// Manifest is a deployment's current revision and every destination it lists.
func (c *Remote) Manifest(ctx context.Context, project, environment string) (Manifest, ObjectID, error) {
	res, err := c.svc.Manifest(ctx, connect.NewRequest(&manifestsv1.ResolveRequest{
		Project: project, Environment: environment,
	}))
	if err != nil {
		return Manifest{}, "", unwire(err)
	}
	m := Manifest{
		Project: res.Msg.GetProject(), Environment: res.Msg.GetEnvironment(), Revision: res.Msg.GetRevision(),
		Object: ObjectID(res.Msg.GetObject()), Whole: res.Msg.GetWhole(),
		Views: map[string]ObjectID{},
	}
	for d, v := range res.Msg.GetViews() {
		m.Views[d] = ObjectID(v)
	}
	for d, h := range res.Msg.GetHosts() {
		if m.Hosts == nil {
			m.Hosts = map[string][]string{}
		}
		m.Hosts[d] = h.GetNames()
	}
	return m, ObjectID(res.Msg.GetId()), nil
}
