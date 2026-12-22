package cm

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/samyfodil/musql/boost"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// generated.go is the labels cm draws: each deployment's generated domain, and the
// SRV id of each proxy resource of a deployment. A label is made on the first ask
// and kept across the deployment's deploys. A row is never removed, so a label once
// given is never given to another.

// LabelLength is how many characters a label has: base32, so 40 bits.
const LabelLength = 8

// labelTries bounds the draws for a label nothing holds yet.
const labelTries = 16

var errNoFreeLabel = errors.New("cm: no free label was drawn")

// drawn is a table of labels drawn at random, one row per key.
type drawn struct {
	table               string
	key                 []string
	read, taken, insert string
}

func drawnIn(table string, key ...string) drawn {
	return drawn{
		table:  table,
		key:    key,
		read:   "SELECT label FROM " + table + " WHERE " + strings.Join(key, " = ? AND ") + " = ?",
		taken:  "SELECT count(*) FROM " + table + " WHERE label = ?",
		insert: "INSERT INTO " + table + " (" + strings.Join(key, ", ") + ", label, at) VALUES (" + strings.Repeat("?, ", len(key)+1) + "?)",
	}
}

func (d drawn) schema() table {
	return table{d.table, strings.Join(d.key, " TEXT NOT NULL, ") + " TEXT NOT NULL, label TEXT NOT NULL UNIQUE, at INTEGER NOT NULL, PRIMARY KEY (" + strings.Join(d.key, ", ") + ")"}
}

var (
	// generatedLabels is each deployment's label.
	generatedLabels = drawnIn("generated", "project", "environment", "shadow")
	// srvIDs is each proxy resource's id, per deployment.
	srvIDs = drawnIn("srv", "project", "environment", "shadow", "resource")
)

// deployment is a request's deployment, checked.
func deployment(d *cmv1.DeploymentRef) (project, environment, shadow string, err error) {
	if project, err = asProject(d.GetProject()); err != nil || d.GetEnvironment() == "" {
		return "", "", "", fmt.Errorf("%w: project %q, environment %q", cmclient.ErrBadDeployment, d.GetProject(), d.GetEnvironment())
	}
	return project, d.GetEnvironment(), d.GetShadow(), nil
}

// resourceOf is a request's resource of a deployment, checked.
func resourceOf(r *cmv1.ResourceRef) ([]any, error) {
	project, environment, shadow, err := deployment(r.GetDeployment())
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(r.GetResource())
	if err != nil || id == uuid.Nil {
		return nil, fmt.Errorf("%w: resource %q", cmclient.ErrBadDeployment, r.GetResource())
	}
	return []any{project, environment, shadow, id.String()}, nil
}

// labeler draws labels.
type labeler interface{ Label() string }

// randomLabels draws each label from crypto/rand, holding a digit: where the cloud's
// generated zone is the services' zone, a label sits where a service's name does,
// and no service's name has one.
type randomLabels struct{}

func (randomLabels) Label() string {
	for {
		label := strings.ToLower(rand.Text()[:LabelLength])
		if strings.ContainsAny(label, "234567") {
			return label
		}
	}
}

// domainOf is label's domain: the label under the cloud's zone.
func (s *Store) domainOf(label string) *cmv1.GeneratedDomain {
	return &cmv1.GeneratedDomain{Label: label, Fqdn: label + "." + s.cfg.Zone}
}

// srvOf is id's name: <id>.srv under the cloud's services zone, none without one.
func (s *Store) srvOf(id string) *cmv1.SrvName {
	out := &cmv1.SrvName{Id: id}
	if s.cfg.Services != "" {
		out.Fqdn = id + ".srv." + s.cfg.Services
	}
	return out
}

// labelOf is the label d holds for key, read where this node is.
func (s *Store) labelOf(ctx context.Context, d drawn, key []any) (string, error) {
	if ok, err := s.ready(ctx); err != nil || !ok {
		return "", errors.Join(cmclient.ErrNotAssigned, err)
	}
	var label string
	err := s.db.Reads().QueryRow(ctx, d.read, key...).Scan(&label)
	if errors.Is(err, sql.ErrNoRows) {
		return "", cmclient.ErrNotAssigned
	}
	return label, err
}

// draw is key's label in d, drawn and kept when it has none. Only the node leading
// cm's database writes it, so two asks never draw two labels.
func (s *Store) draw(ctx context.Context, d drawn, key []any) (string, error) {
	var label string
	err := s.commit(ctx, func(tx *boost.Tx) ([]string, error) {
		err := tx.QueryRow(ctx, d.read, key...).Scan(&label)
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		for range labelTries {
			label = s.labels.Label()
			var held int
			if err := tx.QueryRow(ctx, d.taken, label).Scan(&held); err != nil {
				return nil, err
			}
			if held == 0 {
				_, err := tx.Exec(ctx, d.insert, append(slices.Clip(key), label, s.now().UnixNano())...)
				return nil, err
			}
		}
		return nil, errNoFreeLabel
	})
	return label, err
}

type generatedHandler struct{ s *Store }

var _ cmv1connect.GeneratedDomainServiceHandler = generatedHandler{}

// Assign draws on the node leading cm's database.
func (h generatedHandler) Assign(ctx context.Context, req *connect.Request[cmv1.DeploymentRef]) (*connect.Response[cmv1.GeneratedDomain], error) {
	project, environment, shadow, err := deployment(req.Msg)
	if err != nil {
		return nil, wire(err)
	}
	key := []any{project, environment, shadow}
	if label, err := h.s.labelOf(ctx, generatedLabels, key); err == nil {
		return connect.NewResponse(h.s.domainOf(label)), nil
	}
	if res, sent, err := onLeader(ctx, h.s, req.Header(), req.Msg, cmv1connect.NewGeneratedDomainServiceClient, cmv1connect.GeneratedDomainServiceClient.Assign); sent {
		return res, err
	}
	label, err := h.s.draw(ctx, generatedLabels, key)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(h.s.domainOf(label)), nil
}

func (h generatedHandler) Get(ctx context.Context, req *connect.Request[cmv1.DeploymentRef]) (*connect.Response[cmv1.GeneratedDomain], error) {
	project, environment, shadow, err := deployment(req.Msg)
	if err != nil {
		return nil, wire(err)
	}
	label, err := h.s.labelOf(ctx, generatedLabels, []any{project, environment, shadow})
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(h.s.domainOf(label)), nil
}

type srvHandler struct{ s *Store }

var _ cmv1connect.SrvServiceHandler = srvHandler{}

// Assign draws on the node leading cm's database.
func (h srvHandler) Assign(ctx context.Context, req *connect.Request[cmv1.ResourceRef]) (*connect.Response[cmv1.SrvName], error) {
	key, err := resourceOf(req.Msg)
	if err != nil {
		return nil, wire(err)
	}
	if id, err := h.s.labelOf(ctx, srvIDs, key); err == nil {
		return connect.NewResponse(h.s.srvOf(id)), nil
	}
	if res, sent, err := onLeader(ctx, h.s, req.Header(), req.Msg, cmv1connect.NewSrvServiceClient, cmv1connect.SrvServiceClient.Assign); sent {
		return res, err
	}
	id, err := h.s.draw(ctx, srvIDs, key)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(h.s.srvOf(id)), nil
}

func (h srvHandler) Get(ctx context.Context, req *connect.Request[cmv1.ResourceRef]) (*connect.Response[cmv1.SrvName], error) {
	key, err := resourceOf(req.Msg)
	if err != nil {
		return nil, wire(err)
	}
	id, err := h.s.labelOf(ctx, srvIDs, key)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(h.s.srvOf(id)), nil
}
