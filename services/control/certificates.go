package control

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
)

// certificates uploads a project's provided certificates to cm: the one way a key
// reaches the cloud, since a key in git is the failure.
type certificates struct{ *door }

// Upload is checked against every name the certificate declares in the
// environments the project has published, as a provided certificate it must cover
// in each. One no environment declares as provided is refused: the declaration is
// deployed first, and the upload covers what it declares.
func (c certificates) Upload(ctx context.Context, req *connect.Request[controlv1.UploadCertificateRequest]) (*connect.Response[controlv1.KeptCertificate], error) {
	at := req.Msg
	ctx, cancel := c.call(ctx)
	defer cancel()
	if err := c.admit(ctx, req.Header(), toUploadCertificate, at.GetProject(), at.GetCertificate()); err != nil {
		return nil, err
	}
	names, err := c.declaredNames(ctx, at.GetProject(), at.GetCertificate())
	if err != nil {
		return nil, err
	}
	ref := &cmv1.CertificateRef{Project: at.GetProject(), Id: at.GetCertificate()}
	issued, err := c.reach.kept.Upload(ctx, ref, at.GetChain(), at.GetKey(), names)
	switch {
	case errors.Is(err, cm.ErrUnfit):
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	case err != nil:
		return nil, forwarded("uploading a certificate", err)
	}
	return connect.NewResponse(keptOf(issued)), nil
}

// declaredNames is every name certificate id declares as provided, across the
// environments project has published.
func (c certificates) declaredNames(ctx context.Context, project, id string) ([]string, error) {
	environments, err := c.reach.table.Environments(ctx, project)
	if err != nil {
		return nil, forwarded("listing deployments", err)
	}
	var names []string
	declared := false
	for _, environment := range environments {
		proj, err := c.deployment(ctx, project, environment)
		if err != nil {
			return nil, err
		}
		d, err := cm.DeclaredOf(project, proj, id)
		if errors.Is(err, cm.ErrUndeclared) {
			continue
		}
		if err != nil {
			return nil, forwarded("reading a certificate", err)
		}
		if !d.Provided {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("environment %s orders certificate %s from acme: declare it source: provided to upload one", environment, id))
		}
		declared = true
		names = append(names, d.Bare()...)
	}
	if !declared {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("no environment of the project declares certificate %s: deploy its declaration, then upload it", id))
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// deployment is what environment of project runs.
func (d *door) deployment(ctx context.Context, project, environment string) (*specs.Project, error) {
	pointer, err := d.reach.table.Resolve(ctx, project, environment)
	if err != nil {
		return nil, forwarded("resolving a deployment", err)
	}
	compiled, err := d.reach.table.Object(ctx, pointer.Object)
	if err != nil {
		return nil, forwarded("reading a deployment", err)
	}
	proj, err := specs.Load(compiled)
	if err != nil {
		return nil, forwarded("reading a deployment", err)
	}
	return proj, nil
}

// keptOf is a certificate cm keeps, as a caller reads it: never its key.
func keptOf(i *cmv1.Issued) *controlv1.KeptCertificate {
	return &controlv1.KeptCertificate{
		Name: i.GetName(), Chain: i.GetChain(), NotAfter: i.GetNotAfter(), KeptAt: i.GetKeptAt(),
		Certificate: i.GetCertificate().GetId(), Names: i.GetNames(),
	}
}
