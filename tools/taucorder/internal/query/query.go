// Package query is every read taucorder's commands and TUI show: the fleet
// as the bridge's identify knows it, and projects, deployments and jobs from
// the services, through generated clients over the bridge's route.
package query

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"time"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	manifestsv1 "github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1/manifestsv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
	"github.com/taubyte/tau/tools/taucorder/internal/bridge"
)

type Fleet interface {
	Nodes() []bridge.Node
}

type Client struct {
	fleet    Fleet
	projects authv1connect.LinkServiceClient
	register manifestsv1connect.ManifestsServiceClient
	jobs     plmv1connect.JobServiceClient
}

// New reads fleet state from f and calls services through hc at base.
func New(f Fleet, hc connect.HTTPClient, base string) *Client {
	return &Client{
		fleet:    f,
		projects: authv1connect.NewLinkServiceClient(hc, base, codec.Option()),
		register: manifestsv1connect.NewManifestsServiceClient(hc, base, codec.Option()),
		jobs:     plmv1connect.NewJobServiceClient(hc, base, codec.Option()),
	}
}

var _ connect.HTTPClient = (*http.Client)(nil)

// Node is a peer and the tau protocols it speaks, as identify learned them from
// the peer itself.
type Node struct {
	Peer    string   `json:"peer"`
	Serving []string `json:"serving"`
	Address []string `json:"addresses"`
}

func (c *Client) Nodes() []Node {
	var out []Node
	for _, n := range c.fleet.Nodes() {
		serving := make([]string, len(n.Serving))
		for i, id := range n.Serving {
			serving[i] = string(id)
		}
		out = append(out, Node{Peer: n.Peer.String(), Serving: serving, Address: slices.Clone(n.Addresses)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Peer < out[j].Peer })
	return out
}

// Service is one protocol the fleet speaks and who speaks it.
type Service struct {
	Name  string   `json:"name"`
	Nodes []string `json:"nodes"`
}

// Services is every protocol some node speaks, by protocol.
func (c *Client) Services() []Service {
	by := map[string]*Service{}
	for _, n := range c.Nodes() {
		for _, s := range n.Serving {
			row, ok := by[s]
			if !ok {
				row = &Service{Name: s}
				by[s] = row
			}
			row.Nodes = append(row.Nodes, n.Peer)
		}
	}
	out := make([]Service, 0, len(by))
	for _, s := range by {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Project is one project, by id, its org and its name, and the environments it is
// deployed to.
type Project struct {
	ID           string   `json:"id"`
	Org          string   `json:"org"`
	Name         string   `json:"name"`
	Environments []string `json:"environments"`
}

// Projects lists every project of every org, with its deployments.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	list, err := c.projects.Projects(ctx, connect.NewRequest(&authv1.AllProjectsRequest{}))
	if err != nil {
		return nil, err
	}
	out := make([]Project, 0, len(list.Msg.GetProjects()))
	for _, rec := range list.Msg.GetProjects() {
		p := Project{ID: rec.GetId(), Org: rec.GetOrg(), Name: rec.GetName()}
		envs, err := c.register.Environments(ctx, connect.NewRequest(&manifestsv1.ProjectRequest{Project: p.ID}))
		switch {
		case err == nil:
			p.Environments = envs.Msg.GetEnvironments()
		case connect.CodeOf(err) == connect.CodeNotFound:
			// Never deployed: a project, with no environments.
		default:
			return nil, err
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

type Job struct {
	ID         string    `json:"id"`
	Project    string    `json:"project"`
	Status     string    `json:"status"`
	Repository string    `json:"repository"`
	Ref        string    `json:"ref"`
	Commit     string    `json:"commit"`
	Attempt    int32     `json:"attempt"`
	Time       time.Time `json:"time"`
}

// Jobs lists the jobs of project, or of every project when project is "".
func (c *Client) Jobs(ctx context.Context, project string) ([]Job, error) {
	projects := []string{project}
	if project == "" {
		var err error
		if projects, err = c.projectIDs(ctx); err != nil {
			return nil, err
		}
	}
	var out []Job
	for _, p := range projects {
		jobs, err := c.jobsOf(ctx, p)
		if err != nil {
			return nil, err
		}
		out = append(out, jobs...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.After(out[j].Time)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (c *Client) jobsOf(ctx context.Context, project string) ([]Job, error) {
	s, err := c.jobs.List(ctx, connect.NewRequest(&plmv1.ProjectRef{Id: project}))
	if err != nil {
		return nil, err
	}
	var ids []string
	for s.Receive() {
		ids = append(ids, s.Msg().GetId())
	}
	s.Close()
	if err := s.Err(); err != nil {
		return nil, err
	}
	out := make([]Job, 0, len(ids))
	for _, id := range ids {
		j, err := c.Job(ctx, id)
		if err != nil {
			return nil, err
		}
		j.Project = project
		out = append(out, j)
	}
	return out, nil
}

// Job is one job by id.
func (c *Client) Job(ctx context.Context, id string) (Job, error) {
	if id == "" {
		return Job{}, errors.New("no job id")
	}
	got, err := c.jobs.Get(ctx, connect.NewRequest(&plmv1.JobRef{Id: id}))
	if err != nil {
		return Job{}, err
	}
	m := got.Msg
	return Job{
		ID: m.GetId(), Status: status(m.GetStatus()), Repository: m.GetRepositoryKey(),
		Ref: m.GetRef(), Commit: m.GetCommitSha(), Attempt: m.GetAttempt(),
		Time: time.Unix(m.GetTimestamp(), 0).UTC(),
	}, nil
}

func status(s plmv1.JobStatus) string {
	switch s {
	case plmv1.JobStatus_JobStatusOpen:
		return "open"
	case plmv1.JobStatus_JobStatusClaimed:
		return "running"
	case plmv1.JobStatus_JobStatusSuccess:
		return "success"
	case plmv1.JobStatus_JobStatusFailed:
		return "failed"
	case plmv1.JobStatus_JobStatusCancelled:
		return "cancelled"
	}
	return s.String()
}

func (c *Client) projectIDs(ctx context.Context) ([]string, error) {
	list, err := c.projects.Projects(ctx, connect.NewRequest(&authv1.AllProjectsRequest{}))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(list.Msg.GetProjects()))
	for _, rec := range list.Msg.GetProjects() {
		ids = append(ids, rec.GetId())
	}
	return ids, nil
}
