package mock

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"strings"

	"connectrpc.com/connect"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// Issued is a certificate cm hands out for a name: its chain and key in PEM, and for
// a name in a project's own zone, the project and the zone.
type Issued struct {
	Chain, Key    []byte
	Project, Zone string
}

// certs is what the mock issues, and what it refuses.
type certs struct {
	watches    *protocolcache.Server
	issued     map[string]Issued
	refused    map[string]string
	thumbprint string
	asked      []string
}

// ErrNotIssued is a name the mock holds no certificate for.
var ErrNotIssued = errors.New("mock: no certificate is kept for that name")

func normal(name string) string { return strings.ToLower(strings.TrimSuffix(name, ".")) }

func certKey(name string) string { return "certs/" + name }

// Issue has name answered with i from now on, as cm answers its newest issuance;
// a reader holding the last one is told.
func (c *CM) Issue(name string, i Issued) {
	name = normal(name)
	c.mu.Lock()
	c.certs.issued[name] = i
	delete(c.certs.refused, name)
	c.mu.Unlock()
	c.certs.watches.Changed(certKey(name))
}

// Refuse has name refused with why, as cm refuses to order one: a CA that is down,
// a zone not proven to be the project's.
func (c *CM) Refuse(name, why string) {
	name = normal(name)
	c.mu.Lock()
	c.certs.refused[name] = why
	c.mu.Unlock()
	c.certs.watches.Changed(certKey(name))
}

// Thumbprint is the account thumbprint HTTP-01 answers are made from.
func (c *CM) Thumbprint(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.certs.thumbprint = value
}

// Asked is every name a certificate was obtained for, in order.
func (c *CM) Asked() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.certs.asked...)
}

// certificates is c answering cm's certificate service.
type certificates struct {
	cmv1connect.UnimplementedCertificateServiceHandler
	c *CM
}

func (h certificates) issued(name, project string) (Issued, error) {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.c.failing != nil {
		return Issued{}, connect.NewError(connect.CodeUnavailable, h.c.failing)
	}
	if why, ok := h.c.certs.refused[name]; ok {
		return Issued{}, connect.NewError(connect.CodeUnavailable, errors.New(why))
	}
	i, ok := h.c.certs.issued[name]
	if !ok || i.Project != project {
		return Issued{}, connect.NewError(connect.CodeNotFound, ErrNotIssued)
	}
	return i, nil
}

// Obtain records the ask once, outside the read: a read bound to a session is made
// twice, to see nothing changed while it was bound.
func (h certificates) Obtain(_ context.Context, req *connect.Request[cmv1.ObtainRequest]) (*connect.Response[cmv1.Obtained], error) {
	name := normal(req.Msg.GetName())
	h.c.mu.Lock()
	h.c.certs.asked = append(h.c.certs.asked, name)
	h.c.mu.Unlock()
	i, bound, err := protocolcache.Bound(h.c.certs.watches, req.Header(), func() (Issued, protocolcache.Depends, error) {
		var d protocolcache.Depends
		d.Read(certKey(name))
		i, err := h.issued(name, req.Msg.GetProject())
		return i, d, err
	})
	if err != nil {
		return nil, err
	}
	res := connect.NewResponse(&cmv1.Obtained{Chain: i.Chain, Key: i.Key, NotAfter: notAfter(i.Chain), Issuance: name})
	return protocolcache.MarkedResponse(res, bound), nil
}

// Certificate answers the name's own certificate, else the wildcard of the domain it
// sits in, as cm serves a deployment's names.
func (h certificates) Certificate(_ context.Context, req *connect.Request[cmv1.CertificateRequest]) (*connect.Response[cmv1.Issued], error) {
	name := normal(req.Msg.GetName())
	h.c.mu.Lock()
	i, ok := h.c.certs.issued[name]
	if _, parent, deeper := strings.Cut(name, "."); !ok && deeper {
		name = "*." + parent
		i, ok = h.c.certs.issued[name]
	}
	h.c.mu.Unlock()
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, ErrNotIssued)
	}
	return connect.NewResponse(&cmv1.Issued{Name: name, Chain: i.Chain, NotAfter: notAfter(i.Chain), Project: i.Project, Zone: i.Zone}), nil
}

func (h certificates) Thumbprint(context.Context, *connect.Request[cmv1.Empty]) (*connect.Response[cmv1.AccountThumbprint], error) {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.c.failing != nil {
		return nil, connect.NewError(connect.CodeUnavailable, h.c.failing)
	}
	return connect.NewResponse(&cmv1.AccountThumbprint{Value: h.c.certs.thumbprint}), nil
}

func (h certificates) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	return h.c.certs.watches.Watch(ctx, stream)
}

func (h certificates) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(h.c.certs.watches.Forget(req.Msg)), nil
}

// notAfter is when the leaf of a PEM chain expires, zero for one that does not parse.
func notAfter(chain []byte) int64 {
	block, _ := pem.Decode(chain)
	if block == nil {
		return 0
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return 0
	}
	return leaf.NotAfter.Unix()
}
