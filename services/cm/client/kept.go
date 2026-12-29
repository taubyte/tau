package client

import (
	"context"
	"errors"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

// ErrNotKept is a name cm keeps no certificate for.
var ErrNotKept = errors.New("cm: no certificate is kept for that name")

var keeping = refusals{invalid: ErrNotZone, missing: ErrNotKept}

// Kept is the certificates cm keeps, read without their keys.
type Kept struct{ *conns }

// Certificate is the newest certificate cm serves name with, its chain only;
// ErrNotKept when it keeps none.
func (k *Kept) Certificate(ctx context.Context, name string) (*cmv1.Issued, error) {
	return read(ctx, k.conns, &cmv1.CertificateRequest{Name: Normal(name)}, cmv1connect.NewCertificateServiceClient, cmv1connect.CertificateServiceClient.Certificate, keeping)
}
