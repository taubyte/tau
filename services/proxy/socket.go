package proxy

import (
	"cmp"
	"fmt"
	"net"
	"slices"

	"github.com/taubyte/tau/pkg/specs"
)

// An address must be routed to the machine before it can be bound, so a proxy
// listens on all of them and dns answers with the ones the node reports. The only
// port an author writes is one their container binds inside itself.
//
// The client-facing port is the kernel's, published by SRV, so there is no
// collision domain or table to replicate. An empty host binds v4 and v6 alike.

// Transport is what every proxy carries. The vocabulary has no `protocol` field: a
// tunnel here is a reliable ordered stream, so a datagram protocol was never
// servable.
const Transport = "tcp"

// Socket is where a proxy ended up listening, and how a client finds it: an SRV
// lookup of `<ID>.srv.tau.<cloud>` answers with Port.
type Socket struct {
	// ID is the SRV id cm gave the proxy when its deployment was deployed.
	ID string

	// Host is the name a client resolves, e.g. "db.shop.example.com": the first of
	// Names.
	Host string

	// Names is every complete name it answers on: those hosted zones point at it,
	// then its generated one.
	Names []string

	// Protocol is the IANA service the proxy declares it speaks, e.g. "postgres".
	Protocol string

	// Transport is what carries it, e.g. "tcp".
	Transport string

	// Port is what the kernel gave this proxy on this node.
	Port uint16
}

// listen binds this proxy on every address this node has.
func (s *Service) listen(proj *specs.Project, hosts []string, r specs.Resource, id, name string) (net.Listener, Socket, error) {
	// THE KERNEL IS THE ALLOCATOR: an empty host is every address, and port
	// zero is "whichever is free".
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		return nil, Socket{}, fmt.Errorf("proxy: listening for %s: %w", name, err)
	}

	sock := s.socketOf(proj, hosts, r, id, name)
	if a, ok := l.Addr().(*net.TCPAddr); ok {
		sock.Port = uint16(a.Port)
	}
	return l, sock, nil
}

// socketOf is the name a client resolves this proxy by, and the service it declares
// it speaks. An omitted service is the resource's own name, not the name it was
// looked up by through a parent scope.
func (s *Service) socketOf(proj *specs.Project, hosts []string, r specs.Resource, id, name string) Socket {
	declared := specs.ReadProxy(r)
	sock := Socket{
		Names:     s.publishedOf(proj, hosts, id),
		Protocol:  cmp.Or(declared.Service, declared.Name, name),
		Transport: Transport,
	}
	if len(sock.Names) > 0 {
		sock.Host = sock.Names[0]
	}
	return sock
}

// publishedOf is every complete name this proxy publishes: the names hosted zones
// point at it, then its generated one as its deployment was published with it.
func (s *Service) publishedOf(proj *specs.Project, hosts []string, id string) []string {
	var out []string
	for _, h := range s.namesOf(proj, id) {
		if !h.Generated && !h.External {
			out = append(out, h.Fqdn)
		}
	}
	if g := s.generatedOf(proj, hosts, id); g != "" {
		out = append(out, g)
	}
	return out
}

// generatedOf is the complete name the cloud generated for this proxy, among the
// names its deployment was published with.
func (s *Service) generatedOf(proj *specs.Project, hosts []string, id string) string {
	for _, h := range s.namesOf(proj, id) {
		if h.Generated {
			return h.Among(hosts, s.cfg.CloudFqdn)
		}
	}
	return ""
}

// namesOf is every name this proxy answers on.
func (s *Service) namesOf(proj *specs.Project, id string) []specs.Host {
	kind, scope, name, ok := proj.Locate(id)
	if !ok {
		return nil
	}
	var out []specs.Host
	for _, h := range proj.Hosts() {
		if h.Kind == kind && h.Name == name && slices.Equal(h.Scope, scope) {
			out = append(out, h)
		}
	}
	return out
}
