package client

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	taupeer "github.com/taubyte/tau/p2p/peer"
)

// doorEvery is how often a door reports itself to placement.
const doorEvery = 10 * time.Second

// Door is a public service's routes as placement is told of them: where clients
// reach the node it runs on, and the requests it is answering, which its name under
// tau.<cloud> is answered in the order of. It refuses nothing for want of room, so
// its room is whole. Construct it with Client.Door; Close stops its reports, then
// the client.
type Door struct {
	routes   http.Handler
	client   *Client
	handling atomic.Int64

	stop context.CancelFunc
	done chan struct{}
}

// Door is routes answering for service, reported to placement until it is closed.
// The door owns c from then on.
func (c *Client) Door(service string, routes http.Handler) *Door {
	ctx, cancel := context.WithCancel(context.Background())
	d := &Door{routes: routes, client: c, stop: cancel, done: make(chan struct{})}
	go func() {
		defer close(d.done)
		c.Reporting(ctx, service, doorEvery, d)
	}()
	return d
}

func (d *Door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.handling.Add(1)
	defer d.handling.Add(-1)
	d.routes.ServeHTTP(w, r)
}

func (d *Door) Report() Report {
	return Report{Room: 1, Handling: uint64(max(0, d.handling.Load())), Addresses: taupeer.ClientAddresses(d.client.node.Host())}
}

// Close stops the reports, waiting for the last to end, then closes the client. A
// nil door, one never started, closes nothing.
func (d *Door) Close() error {
	if d == nil {
		return nil
	}
	d.stop()
	<-d.done
	return d.client.Close()
}
