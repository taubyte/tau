package forge

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// clock is where forge reads the time: its node's, or a test's.
type clock interface{ Now() time.Time }

// logger is where forge says what it refused and why: most refusals answer a
// stranger with only a status, so the log is the only place the reason exists.
type logger interface {
	Infof(format string, args ...any)
}

// parts is what the door asks the rest of the cloud, each an interface so every
// route runs on httptest with fakes. streams is nil where no git host has a feed.
type parts struct {
	hooks      Hooks
	links      Links
	deliveries Deliveries
	reader     Reader
	queue      Queue
	streams    Streams
	clock      clock
	log        logger
}

// door is forge's public HTTP, at forge.tau.<cloud>, and the git hosts' feeds it
// follows. It binds no port and holds no host.Host.
type door struct {
	parts
	cfg    Config
	router http.Handler

	cached      *hookCache
	hookBuckets *buckets
	globalHooks *bucket

	stopStreams context.CancelFunc
	streaming   sync.WaitGroup
}

func newDoor(cfg Config, p parts) *door {
	d := &door{
		parts:       p,
		cfg:         cfg,
		cached:      newHookCache(cfg, p.clock, p.hooks),
		hookBuckets: newBuckets(cfg, p.clock),
		globalHooks: newBucket(cfg.WebhookRate, p.clock),
	}
	d.router = d.mount()
	return d
}

// mount binds net/http's ServeMux, not pkg/http: pkg/http resolves a route
// variable from the query string before the path (so `?projectId=` would pick the
// HMAC key), and installs no body cap. PathValue reads only the path, a GET on a
// POST route is a 405, and a {wildcard} spans one segment.
func (d *door) mount() http.Handler {
	mux := http.NewServeMux()
	// The one route a stranger reaches. Everything it does is in webhook.go, in the
	// order it does it. No /ping: this process tells the internet nothing unasked.
	mux.HandleFunc("POST /hook/{projectId}", d.handleWebhook)
	return mux
}

// follow starts one subscription per git host with a feed; a no-op without
// streams.
func (d *door) follow(ctx context.Context) {
	if d.streams == nil {
		return
	}
	ctx, d.stopStreams = context.WithCancel(ctx)
	for _, host := range d.streams.Hosts() {
		d.streaming.Add(1)
		go func() {
			defer d.streaming.Done()
			d.subscribe(ctx, host)
		}()
	}
}

// stop ends the subscriptions and waits for them.
func (d *door) stop() {
	if d.stopStreams != nil {
		d.stopStreams()
		d.streaming.Wait()
	}
}
