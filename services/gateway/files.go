package gateway

import (
	"context"
	"errors"
	"net/http"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	worker "github.com/taubyte/tau/services/worker/client"
)

// files.go is a route whose handler is a package: its built files, which a worker
// serves. The gateway forwards the route to one placement advises, as it forwards
// any other; nothing runs to read a file.

// packageKind is a route handing a request to a package's files.
const packageKind = specs.GatewayRoutesEntryHandlerKindPackage

// serveFiles has a worker answer a request from the package the route names, or
// says why not.
func (s *Service) serveFiles(ctx context.Context, m match, p *specs.Project, projectName, environment string, req *invoke.Request) (*invoke.Response, int, string) {
	at := worker.CalleeOf(p, m.address(projectName, environment))
	h := m.handler()
	res, err := s.workers.Files(ctx, at, site.Serving{Mode: h.Mode, Index: h.Index, NotFound: h.NotFound}, req.Method, req.Path)
	switch {
	case err == nil:
		return res, 0, ""
	case errors.Is(err, specs.ErrNotFound):
		return nil, http.StatusNotFound, "no package " + at.Name + " in this environment"
	case errors.Is(err, worker.ErrNoArtifact):
		return nil, statusFor(err), "this package has not been built"
	}
	s.logger.Warnf("%s/%s package %s: %v", projectName, environment, at.Name, err)
	return nil, statusFor(err), whyNot(err, "this package's files could not be read")
}

// Close releases what Start opened for this gateway.
func (s *Service) Close() error {
	var errs []error
	s.closeOnce.Do(func() {
		for _, c := range s.owned {
			errs = append(errs, c.Close())
		}
	})
	return errors.Join(errs...)
}
