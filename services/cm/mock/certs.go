package mock

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// Issued is a certificate cm hands out: its chain and key in PEM. One a project's
// certificate holds is Provided when it was uploaded rather than ordered.
type Issued struct {
	Chain, Key []byte
	Provided   bool
}

// certs is what the mock issues, by name and by project certificate, and what it
// refuses.
type certs struct {
	watches *protocolcache.Server
	issued  map[string]Issued
	held    map[string]Issued
	refused map[string]string
	// open is each HTTP-01 answer held open, by host and token.
	open  map[string]string
	asked []string
}

func openKey(host, token string) string { return normal(host) + "/" + token }

func heldKey(project, id string) string { return "held/" + project + "/" + id }

// heldAt is where a project's certificate is held from one source: an upload and
// an order for one certificate are each its own, as cm keeps them.
func heldAt(project, id string, provided bool) string {
	if provided {
		return heldKey(project, id) + "/provided"
	}
	return heldKey(project, id) + "/ordered"
}

// Hold has a project's certificate answered with i from now on, as cm answers its
// newest issuance from i's source; a reader holding the last one is told.
func (c *CM) Hold(project, id string, i Issued) {
	c.mu.Lock()
	c.certs.held[heldAt(project, id, i.Provided)] = i
	c.mu.Unlock()
	c.certs.watches.Changed(heldKey(project, id))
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

// OpenChallenge holds answer open for token on host, as cm does while the CA looks.
func (c *CM) OpenChallenge(host, token, answer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.certs.open[openKey(host, token)] = answer
}

// CloseChallenge withdraws the answer for token on host, as cm does once the CA
// decided.
func (c *CM) CloseChallenge(host, token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.certs.open, openKey(host, token))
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

func (h certificates) issued(name string) (Issued, error) {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.c.failing != nil {
		return Issued{}, connect.NewError(connect.CodeUnavailable, h.c.failing)
	}
	if why, ok := h.c.certs.refused[name]; ok {
		return Issued{}, connect.NewError(connect.CodeUnavailable, errors.New(why))
	}
	i, ok := h.c.certs.issued[name]
	if !ok {
		return Issued{}, connect.NewError(connect.CodeNotFound, ErrNotIssued)
	}
	return i, nil
}

// heldFor is what a project's certificate is answered with, refused as cm refuses
// it: nothing held, one of the other source, or one missing a name declared.
func (h certificates) heldFor(req *cmv1.ObtainRequest) (Issued, error) {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.c.failing != nil {
		return Issued{}, connect.NewError(connect.CodeUnavailable, h.c.failing)
	}
	ref := req.GetCertificate()
	i, ok := h.c.certs.held[heldAt(ref.GetProject(), ref.GetId(), req.GetProvided())]
	if !ok {
		return Issued{}, connect.NewError(connect.CodeNotFound, ErrNotIssued)
	}
	var names []string
	for _, n := range req.GetNames() {
		names = append(names, n.GetName())
	}
	if leaf := leafOf(i.Chain); leaf != nil {
		if missing := cmclient.Uncovered(leaf, names); len(missing) > 0 {
			return Issued{}, connect.NewError(connect.CodeNotFound, fmt.Errorf("mock: certificate %s does not cover %s", ref.GetId(), strings.Join(missing, ", ")))
		}
	}
	return i, nil
}

// Obtain records the ask once, outside the read: a read bound to a session is made
// twice, to see nothing changed while it was bound. A project's certificate is
// asked as "certificate <id>".
func (h certificates) Obtain(_ context.Context, req *connect.Request[cmv1.ObtainRequest]) (*connect.Response[cmv1.Obtained], error) {
	name, key := normal(req.Msg.GetName()), certKey(normal(req.Msg.GetName()))
	if ref := req.Msg.GetCertificate(); ref != nil {
		name, key = "certificate "+ref.GetId(), heldKey(ref.GetProject(), ref.GetId())
	}
	h.c.mu.Lock()
	h.c.certs.asked = append(h.c.certs.asked, name)
	h.c.mu.Unlock()
	i, bound, err := protocolcache.Bound(h.c.certs.watches, req.Header(), func() (Issued, protocolcache.Depends, error) {
		var d protocolcache.Depends
		d.Read(key)
		if req.Msg.GetCertificate() != nil {
			i, err := h.heldFor(req.Msg)
			return i, d, err
		}
		i, err := h.issued(name)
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
	if ref := req.Msg.GetCertificate(); ref != nil {
		h.c.mu.Lock()
		i, ok := h.c.certs.held[heldAt(ref.GetProject(), ref.GetId(), req.Msg.GetProvided())]
		h.c.mu.Unlock()
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, ErrNotIssued)
		}
		return connect.NewResponse(&cmv1.Issued{Chain: i.Chain, NotAfter: notAfter(i.Chain), Certificate: ref, Names: namesOf(i.Chain), Provided: i.Provided}), nil
	}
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
	return connect.NewResponse(&cmv1.Issued{Name: name, Chain: i.Chain, NotAfter: notAfter(i.Chain)}), nil
}

// Upload holds a provided certificate checked as cm checks one.
func (h certificates) Upload(_ context.Context, req *connect.Request[cmv1.UploadRequest]) (*connect.Response[cmv1.Issued], error) {
	ref := req.Msg.GetCertificate()
	if ref.GetProject() == "" || ref.GetId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, cmclient.ErrBadCertificate)
	}
	chain, leaf, err := cmclient.Fit(req.Msg.GetChain(), req.Msg.GetKey(), req.Msg.GetNames(), time.Now())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	h.c.Hold(ref.GetProject(), ref.GetId(), Issued{Chain: chain, Key: req.Msg.GetKey(), Provided: true})
	return connect.NewResponse(&cmv1.Issued{Chain: chain, NotAfter: leaf.NotAfter.Unix(), KeptAt: time.Now().Unix(), Certificate: ref, Names: namesOf(chain), Provided: true}), nil
}

// Challenge answers what is held open for the host and token asked, NotFound for
// anything else.
func (h certificates) Challenge(_ context.Context, req *connect.Request[cmv1.ChallengeRequest]) (*connect.Response[cmv1.ChallengeAnswer], error) {
	h.c.mu.Lock()
	defer h.c.mu.Unlock()
	if h.c.failing != nil {
		return nil, connect.NewError(connect.CodeUnavailable, h.c.failing)
	}
	answer, ok := h.c.certs.open[openKey(req.Msg.GetHost(), req.Msg.GetToken())]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, cmclient.ErrNoAnswer)
	}
	return connect.NewResponse(&cmv1.ChallengeAnswer{KeyAuthorization: answer}), nil
}

func (h certificates) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	return h.c.certs.watches.Watch(ctx, stream)
}

func (h certificates) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(h.c.certs.watches.Forget(req.Msg)), nil
}

// notAfter is when the leaf of a PEM chain expires, zero for one that does not parse.
func notAfter(chain []byte) int64 {
	if leaf := leafOf(chain); leaf != nil {
		return leaf.NotAfter.Unix()
	}
	return 0
}

// namesOf is what the leaf of a PEM chain names, sorted.
func namesOf(chain []byte) []string {
	leaf := leafOf(chain)
	if leaf == nil {
		return nil
	}
	out := append([]string(nil), leaf.DNSNames...)
	slices.Sort(out)
	return out
}

// leafOf is a PEM chain's leaf, nil for one that does not parse: a test's stand-in
// chain is answered as given.
func leafOf(chain []byte) *x509.Certificate {
	block, _ := pem.Decode(chain)
	if block == nil {
		return nil
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}
