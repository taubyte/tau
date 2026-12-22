// Package fixture is a small swarm for taucorder's unit tests: real libp2p
// hosts on loopback, serving the real generated v2 handlers over p2p/rpc,
// backed by in-memory fakes. It is imported only by tests.
package fixture

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	manifestsv1 "github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1/manifestsv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
)

// Host is a loopback libp2p host closed with the test.
func Host(t testing.TB) host.Host {
	t.Helper()
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// Connect dials b from a.
func Connect(t testing.TB, a, b host.Host) {
	t.Helper()
	if err := a.Connect(context.Background(), peer.AddrInfo{ID: b.ID(), Addrs: b.Addrs()}); err != nil {
		t.Fatal(err)
	}
}

// Serve listens on h with what mount returns, on the protocol of its service:
//
//	fixture.Serve(t, h, cloud.Manifests)
func Serve(t testing.TB, h host.Host, mount func() (string, http.Handler)) protocol.ID {
	t.Helper()
	service, handler := mount()
	id := rpc.Protocol(service)
	s, err := rpc.Listen(context.Background(), h, id, handler)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return id
}

type Cloud struct {
	mu       sync.Mutex
	Projects map[string][2]string // id -> its org and its name
	Envs     map[string][]string  // project -> environments
	Jobs     map[string][]*plmv1.Job
	// Ghosts are job ids List names that Get does not know.
	Ghosts map[string][]string
	// Calls counts calls per method, by "Service/Method".
	Calls map[string]int
	// Published records Publish calls.
	Published []string
}

// NewCloud is a cloud with two projects and three jobs.
func NewCloud() *Cloud {
	return &Cloud{
		Projects: map[string][2]string{"p1": {"acme", "shop"}, "p2": {"acme", "blog"}},
		Envs:     map[string][]string{"p1": {"main", "staging"}},
		Jobs: map[string][]*plmv1.Job{
			"p1": {
				{Id: "j1", Status: plmv1.JobStatus_JobStatusSuccess, RepositoryKey: "github/1", Ref: "refs/heads/main", CommitSha: "0123456789abcdef", Timestamp: 1700000000, Attempt: 1},
				{Id: "j2", Status: plmv1.JobStatus_JobStatusFailed, RepositoryKey: "github/1", Ref: "refs/heads/dev", CommitSha: "fedcba", Timestamp: 1700000100, Attempt: 2},
			},
			"p2": {
				{Id: "j3", Status: plmv1.JobStatus_JobStatusClaimed, RepositoryKey: "github/2", Ref: "refs/heads/main", CommitSha: "abc", Timestamp: 1700000050, Attempt: 1},
			},
		},
		Calls: map[string]int{},
	}
}

func (c *Cloud) count(name string) {
	c.mu.Lock()
	c.Calls[name]++
	c.mu.Unlock()
}

// Count is how often name was called.
func (c *Cloud) Count(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.Calls[name]
}

// Manifests serves ManifestsService.
func (c *Cloud) Manifests() (string, http.Handler) {
	_, h := manifestsv1connect.NewManifestsServiceHandler(&manifestsHandler{c: c}, codec.Option())
	return manifestsv1connect.ManifestsServiceName, h
}

// Auth serves LinkService.
func (c *Cloud) Auth() (string, http.Handler) {
	_, h := authv1connect.NewLinkServiceHandler(&auth{c: c}, codec.Option())
	return authv1connect.LinkServiceName, h
}

// PLM serves JobService.
func (c *Cloud) Build() (string, http.Handler) {
	_, h := plmv1connect.NewJobServiceHandler(&jobs{c: c}, codec.Option())
	return plmv1connect.JobServiceName, h
}

type manifestsHandler struct {
	manifestsv1connect.UnimplementedManifestsServiceHandler
	c *Cloud
}

func (r *manifestsHandler) Environments(_ context.Context, req *connect.Request[manifestsv1.ProjectRequest]) (*connect.Response[manifestsv1.Deployments], error) {
	r.c.count("ManifestsService/Environments")
	envs, ok := r.c.Envs[req.Msg.GetProject()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no deployments for %s", req.Msg.GetProject()))
	}
	return connect.NewResponse(&manifestsv1.Deployments{Environments: envs}), nil
}

type auth struct {
	authv1connect.UnimplementedLinkServiceHandler
	c *Cloud
}

func (a *auth) Projects(_ context.Context, _ *connect.Request[authv1.AllProjectsRequest]) (*connect.Response[authv1.ListOrgProjectsResponse], error) {
	a.c.count("LinkService/Projects")
	out := &authv1.ListOrgProjectsResponse{}
	for _, id := range []string{"p1", "p2"} {
		if n, ok := a.c.Projects[id]; ok {
			out.Projects = append(out.Projects, &authv1.OrgProject{Id: id, Org: n[0], Name: n[1]})
		}
	}
	return connect.NewResponse(out), nil
}

func (r *manifestsHandler) Publish(_ context.Context, req *connect.Request[manifestsv1.PublishRequest]) (*connect.Response[manifestsv1.PublishResponse], error) {
	r.c.count("ManifestsService/Publish")
	r.c.mu.Lock()
	r.c.Published = append(r.c.Published, req.Msg.GetProject())
	r.c.mu.Unlock()
	return connect.NewResponse(&manifestsv1.PublishResponse{Object: "obj"}), nil
}

type jobs struct {
	plmv1connect.UnimplementedJobServiceHandler
	c *Cloud
}

func (j *jobs) List(_ context.Context, req *connect.Request[plmv1.ProjectRef], s *connect.ServerStream[plmv1.JobRef]) error {
	j.c.count("JobService/List")
	for _, job := range j.c.Jobs[req.Msg.GetId()] {
		if err := s.Send(&plmv1.JobRef{Id: job.GetId()}); err != nil {
			return err
		}
	}
	for _, id := range j.c.Ghosts[req.Msg.GetId()] {
		if err := s.Send(&plmv1.JobRef{Id: id}); err != nil {
			return err
		}
	}
	return nil
}

func (j *jobs) Get(_ context.Context, req *connect.Request[plmv1.JobRef]) (*connect.Response[plmv1.Job], error) {
	j.c.count("JobService/Get")
	for _, list := range j.c.Jobs {
		for _, job := range list {
			if job.GetId() == req.Msg.GetId() {
				return connect.NewResponse(job), nil
			}
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no job %s", req.Msg.GetId()))
}

func (j *jobs) Follow(_ context.Context, req *connect.Request[plmv1.FollowRequest], s *connect.ServerStream[plmv1.Job_Event]) error {
	j.c.count("JobService/Follow")
	for i := range 3 {
		if err := s.Send(&plmv1.Job_Event{Kind: &plmv1.Job_Event_Message{Message: fmt.Sprintf("line %d", i)}, Offset: int64(i + 1)}); err != nil {
			return err
		}
	}
	return s.Send(&plmv1.Job_Event{Kind: &plmv1.Job_Event_Status{Status: plmv1.JobStatus_JobStatusSuccess}, Offset: 3})
}
