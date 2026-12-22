package plm

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	cm "github.com/taubyte/tau/services/cm/client"
	placements "github.com/taubyte/tau/services/placement/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
	"github.com/taubyte/tau/services/plm/ingress"
	"github.com/taubyte/tau/services/plm/jobs"
)

// Service is the plm service as an instance runs it: the queue and the job
// records, and the routes in front of them, attached to the node's HTTP at
// plm.tau.<cloud> (D111).
type Service interface {
	jobs.Service
	service.Public
}

// config is the plm service's section, and the cloud-wide keys it reads. The
// queue reads its own (jobs.Config) from the same section.
type config struct {
	ingress.Config `yaml:",inline"`

	CloudFqdn string    `yaml:"cloudfqdn,omitempty"`
	CM        cm.Config `yaml:"cm,omitempty"`
}

// server is the plm service: the queue and the job records (control), the routes
// in front of them (ingress, which Start built), and what Start opened for them, closed
// with them.
type server struct {
	*ingress.Service
	h       service.Host
	cfg     config
	control jobs.Service
	also    []io.Closer

	// named is the certificate its routes answer plm.tau.<cloud> with, and reports
	// the routes as placement is told of them.
	named   *cm.Named
	reports *placements.Door
}

var _ Service = (*server)(nil)

// Start builds the service from its instance: the queue a raft group the
// instance opens and the job records a database on the peer (the control,
// services/plm/jobs), then the routes in front of them, asking that control
// in-process and the other plm nodes over p2p when it does not lead; auth
// reached by discovery, a project's links and their credentials from auth, logs in
// storage, and its certificate from cm.
func (f *server) Descriptor() service.Descriptor { return plmclient.Descriptor }

func (f *server) Start(ctx context.Context) error {
	if f.Service != nil {
		return errors.New("build: already started")
	}
	h, cfg := f.h, f.cfg
	if err := f.control.Start(ctx); err != nil {
		return err
	}
	jobs := f.jobs(h)
	var at cm.HostConfig
	if err := h.Config(&at); err != nil {
		return fmt.Errorf("plm: %w", err)
	}
	var err error
	if f.named, err = cm.New(h.Peer()).Named(at, h.Cloud()); err != nil {
		return fmt.Errorf("plm: %w", err)
	}
	f.also = append(f.also, f.named)
	svc, err := ingress.New(h, cfg.Config, jobs,
		ingress.WithLogger(logging.Logger("tau.plm").Infof),
		ingress.WithCloudFqdn(cfg.CloudFqdn))
	if err != nil {
		return err
	}
	f.Service = svc
	f.also = append(f.also, svc)
	// ITS NAME IS ANSWERED BY PLACEMENT, from the nodes reporting these routes.
	f.reports = placements.New(h.Peer()).Door(plmclient.Descriptor.Name, svc.Handler())
	f.also = append(f.also, f.reports)
	return nil
}

// jobs is the routes' jobs: this node's control in-process, and the other plm nodes
// over p2p when it does not lead.
func (f *server) jobs(h service.Host) ingress.Jobs {
	elsewhere := plmclient.New(h.Peer()).Others()
	f.also = append(f.also, elsewhere)
	return routed{here: f.control.Local(), elsewhere: elsewhere, queue: f.control}
}

// Close stops the control, then what Start opened for them.
func (f *server) Close() error {
	errs := []error{f.control.Close()}
	for i := len(f.also) - 1; i >= 0; i-- {
		errs = append(errs, f.also[i].Close())
	}
	f.also = nil
	return errors.Join(errs...)
}

// WaitForLeader and Local are the control's.
func (f *server) WaitForLeader(ctx context.Context) error { return f.control.WaitForLeader(ctx) }

func (f *server) Local() jobs.Local { return f.control.Local() }

// Certificate is what a handshake for plm.tau.<cloud> is answered with.
func (f *server) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return f.named.Certificate(hello)
}

// Public is plm's routes, which the node's HTTP serves at plm.tau.<cloud>; nil
// before Start.
func (f *server) Public() http.Handler {
	if f.reports == nil {
		return nil
	}
	return f.reports
}
