package mock

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

var (
	// ErrBadDeployment is a deployment that is not a project id and an environment, or
	// a resource of one that is not a resource id.
	ErrBadDeployment = errors.New("mock: a deployment is a project id and an environment, and its resource a resource id")
	// ErrNotAssigned is a deployment the mock has given no generated domain yet, or a
	// proxy no SRV id.
	ErrNotAssigned = errors.New("mock: nothing is assigned to it yet")
)

// LabelOf is the generated label the mock gives a deployment, so a test knows it
// before asking: seven base32 characters of its hash and a digit, as cm's labels
// always hold one.
func LabelOf(project, environment, shadow string) string {
	return labelOf(project, environment, shadow)
}

// SrvOf is the SRV id the mock gives a proxy resource of a deployment, drawn as
// LabelOf draws a label.
func SrvOf(project, environment, shadow, resource string) string {
	return labelOf(project, environment, shadow, resource)
}

func labelOf(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	const digits = "234567"
	return strings.ToLower(base32.StdEncoding.EncodeToString(sum[:])[:7]) + string(digits[int(sum[31])%len(digits)])
}

// keyOf is a deployment, or a resource of one, as the mock keeps it.
func keyOf(parts ...string) string {
	if parts[2] == "" {
		parts = append(parts[:2:2], parts[3:]...)
	}
	return strings.Join(parts, "/")
}

// InZone has the mock name each generated domain under zone, the cloud's generated
// zone.
func (c *CM) InZone(zone string) *CM {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.zone = normal(zone)
	return c
}

// UnderServices has the mock name each SRV id under zone, the cloud's services zone.
func (c *CM) UnderServices(zone string) *CM {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.services = normal(zone)
	return c
}

// Assign gives the deployment its domain, as a first deploy would, and is its label.
func (c *CM) Assign(project, environment, shadow string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.labelled(LabelOf(project, environment, shadow), project, environment, shadow)
}

// AssignSrv gives the proxy its SRV id, as a first deploy would, and is the id.
func (c *CM) AssignSrv(project, environment, shadow, resource string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.labelled(SrvOf(project, environment, shadow, resource), project, environment, shadow, resource)
}

// labelled is the label held for parts, label when none is.
func (c *CM) labelled(label string, parts ...string) string {
	key := keyOf(parts...)
	if held := c.labels[key]; held != "" {
		return held
	}
	c.labels[key] = label
	c.assigned = append(c.assigned, key)
	return label
}

// Assigned is every deployment the mock gave a domain and every proxy it gave an SRV
// id, as "project/environment[/shadow][/resource]", in order.
func (c *CM) Assigned() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.assigned...)
}

// held is the label for parts, drawn when assign and none is held yet.
func (c *CM) held(assign bool, parts ...string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failing != nil {
		return "", connect.NewError(connect.CodeUnavailable, c.failing)
	}
	id, err := uuid.Parse(parts[0])
	if err != nil || id == uuid.Nil || parts[1] == "" {
		return "", connect.NewError(connect.CodeInvalidArgument, ErrBadDeployment)
	}
	parts[0] = id.String()
	if len(parts) > 3 {
		r, err := uuid.Parse(parts[3])
		if err != nil || r == uuid.Nil {
			return "", connect.NewError(connect.CodeInvalidArgument, ErrBadDeployment)
		}
		parts[3] = r.String()
	}
	label := c.labels[keyOf(parts...)]
	switch {
	case label == "" && !assign:
		return "", connect.NewError(connect.CodeNotFound, ErrNotAssigned)
	case label == "":
		label = c.labelled(labelOf(parts...), parts...)
	}
	return label, nil
}

// generated is c answering cm's generated-domain service.
type generated struct {
	cmv1connect.UnimplementedGeneratedDomainServiceHandler
	c *CM
}

func (g generated) answer(d *cmv1.DeploymentRef, assign bool) (*connect.Response[cmv1.GeneratedDomain], error) {
	label, err := g.c.held(assign, d.GetProject(), d.GetEnvironment(), d.GetShadow())
	if err != nil {
		return nil, err
	}
	out := &cmv1.GeneratedDomain{Label: label}
	if zone := g.c.zoneOf(); zone != "" {
		out.Fqdn = label + "." + zone
	}
	return connect.NewResponse(out), nil
}

func (g generated) Assign(_ context.Context, req *connect.Request[cmv1.DeploymentRef]) (*connect.Response[cmv1.GeneratedDomain], error) {
	return g.answer(req.Msg, true)
}

func (g generated) Get(_ context.Context, req *connect.Request[cmv1.DeploymentRef]) (*connect.Response[cmv1.GeneratedDomain], error) {
	return g.answer(req.Msg, false)
}

// srv is c answering cm's SRV id service.
type srv struct {
	cmv1connect.UnimplementedSrvServiceHandler
	c *CM
}

func (s srv) answer(r *cmv1.ResourceRef, assign bool) (*connect.Response[cmv1.SrvName], error) {
	d := r.GetDeployment()
	id, err := s.c.held(assign, d.GetProject(), d.GetEnvironment(), d.GetShadow(), r.GetResource())
	if err != nil {
		return nil, err
	}
	out := &cmv1.SrvName{Id: id}
	if zone := s.c.servicesOf(); zone != "" {
		out.Fqdn = id + ".srv." + zone
	}
	return connect.NewResponse(out), nil
}

func (s srv) Assign(_ context.Context, req *connect.Request[cmv1.ResourceRef]) (*connect.Response[cmv1.SrvName], error) {
	return s.answer(req.Msg, true)
}

func (s srv) Get(_ context.Context, req *connect.Request[cmv1.ResourceRef]) (*connect.Response[cmv1.SrvName], error) {
	return s.answer(req.Msg, false)
}

func (c *CM) zoneOf() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.zone
}

func (c *CM) servicesOf() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.services
}
