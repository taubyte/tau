package instance

import (
	"net"
	"net/http"
	"strings"

	"github.com/taubyte/tau/core/service"
)

// byHost is the node's HTTP: a request for <name>.tau.<cloud> goes to the public
// service this node runs under that name, as v1's services attached to the node's
// HTTP, and every other one to the gateway.
type byHost struct{ node *Instance }

func (b byHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p, ok := b.node.public(b.node.serviceNamed(r.Host)); ok {
		p.Public().ServeHTTP(w, r)
		return
	}
	if f := b.node.front(); f != nil {
		f.Handler().ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// serviceNamed is the service a host names, <name>.tau.<cloud>, or "".
func (n *Instance) serviceNamed(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	zone := service.Zone(n.cfg.Cloud)
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	name, ok := strings.CutSuffix(host, "."+zone)
	if zone == "" || !ok || name == "" || strings.Contains(name, ".") {
		return ""
	}
	return name
}

// public is the public service this node runs under name, once it serves.
func (n *Instance) public(name string) (service.Public, bool) {
	if name == "" {
		return nil, false
	}
	n.runningMu.Lock()
	defer n.runningMu.Unlock()
	for _, r := range n.running {
		if p, ok := r.Service.(service.Public); ok && r.Name == name && p.Public() != nil {
			return p, true
		}
	}
	return nil, false
}

// servesPublic reports whether this node runs a public service.
func (n *Instance) servesPublic() bool {
	n.runningMu.Lock()
	defer n.runningMu.Unlock()
	for _, r := range n.running {
		if _, ok := r.Service.(service.Public); ok {
			return true
		}
	}
	return false
}

// Publics is every public service this node runs, by name, for a composer serving
// each on an address of its own (dream does).
func (n *Instance) Publics() map[string]http.Handler {
	n.runningMu.Lock()
	defer n.runningMu.Unlock()
	out := map[string]http.Handler{}
	for _, r := range n.running {
		if p, ok := r.Service.(service.Public); ok && r.Name != "" {
			if h := p.Public(); h != nil {
				out[r.Name] = h
			}
		}
	}
	return out
}
