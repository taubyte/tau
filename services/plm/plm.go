// Package plm is the plm service as an instance runs it: the only part of a cloud
// forges and people reach. It is built here, since the package serving its routes
// may not import the forges and the p2p it is reached through (boundary_test.go).
package plm

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/plm/jobs"
)

// New makes the plm service on its node, refusing a section it cannot run with:
// its queue's and its routes'.
func New(h service.Host) (service.Service, error) {
	var cfg config
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	if err := cfg.Config.Valid(); err != nil {
		return nil, err
	}
	control, err := jobs.New(h)
	if err != nil {
		return nil, err
	}
	return &server{h: h, cfg: cfg, control: control}, nil
}
