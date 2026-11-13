package instance

import (
	"net"
	"net/http"
	"strings"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/services/cm"
)

// byHost is the node's HTTP: a request for <name>.tau.<cloud> goes to the public
// service this node runs under that name, as v1's services attached to the node's
// HTTP, and every other one to the gateway.
type byHost struct{ node *Instance }

func (b byHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h, ok := b.node.public(b.node.serviceNamed(r.Host)); ok {
		h.ServeHTTP(w, r)
		return
	}
	if g := b.node.runningGateway(); g != nil {
		g.Handler().ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// serviceNamed is the service a host names, <name>.tau.<cloud>, or "".
func (n *Instance) serviceNamed(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	zone := cm.ServicesZone(n.cfg.Cloud)
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	name, ok := strings.CutSuffix(host, "."+zone)
	if zone == "" || !ok || name == "" || strings.Contains(name, ".") {
		return ""
	}
	return name
}

// public is the handler of the public service this node runs under name.
func (n *Instance) public(name string) (http.Handler, bool) {
	if name == "" {
		return nil, false
	}
	n.runningMu.Lock()
	defer n.runningMu.Unlock()
	for _, r := range n.running {
		if p, ok := r.Service.(service.Public); ok && r.Name == name {
			h := p.Public()
			return h, h != nil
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
