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
	network    Network
	clock      clock
	log        logger
}

// door is forge's public HTTP, at forge.tau.<cloud>, the git hosts' feeds it
// follows, and the links' heads it reads. It binds no port and holds no host.Host.
type door struct {
	parts
	cfg    Config
	router http.Handler

	cached      *hookCache
	hookBuckets *buckets
	globalHooks *bucket

	stopRunning context.CancelFunc
	running     sync.WaitGroup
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

// run reads the links' heads, and holds one subscription per git host with a feed.
func (d *door) run(ctx context.Context) {
	ctx, d.stopRunning = context.WithCancel(ctx)
	d.background(func() { d.watch(ctx) })
	if d.streams == nil {
		return
	}
	for _, host := range d.streams.Hosts() {
		d.background(func() { d.subscribe(ctx, host) })
	}
}

func (d *door) background(f func()) {
	d.running.Add(1)
	go func() {
		defer d.running.Done()
		f()
	}()
}

// stop ends what run started and waits for it.
func (d *door) stop() {
	if d.stopRunning != nil {
		d.stopRunning()
		d.running.Wait()
	}
}
