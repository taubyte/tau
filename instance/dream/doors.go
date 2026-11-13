package dream

import (
	"net"
	"net/http"
	"time"

	"github.com/taubyte/tau/instance"
)

// doors serves each public service a node runs on a loopback port of its own:
// dream runs no node HTTP to route them by host name (D111), so a client reaches
// each at the address dream reports.
type doors struct {
	servers []*http.Server
	addrs   map[string]net.Addr
}

func serveDoors(n *instance.Instance) (*doors, error) {
	d := &doors{addrs: map[string]net.Addr{}}
	for name, h := range n.Publics() {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			d.Close()
			return nil, err
		}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		go srv.Serve(l)
		d.servers = append(d.servers, srv)
		d.addrs[name] = l.Addr()
	}
	return d, nil
}

func (d *doors) Close() error {
	for _, s := range d.servers {
		s.Close()
	}
	return nil
}

// DoorAddr is where dream serves the public service name on the node of peerID,
// nil when that node runs none.
func (u *Cloud) DoorAddr(peerID, name string) net.Addr {
	u.runningMu.Lock()
	defer u.runningMu.Unlock()
	if d := u.doors[peerID]; d != nil {
		return d.addrs[name]
	}
	return nil
}
