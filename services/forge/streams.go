package forge

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/taubyte/tau/pkg/git/repokey"
)

// streams.go is a second source of pushes, not a second pipeline: a push from a
// git host's event feed (Gerrit) goes the webhook's way. Every forge node holds
// every stream; plm's job id dedups. A stream has no replay, so on every accepted
// subscription and every StreamResync the branch heads of every proven
// repository are handed to plm again, which is idempotent.

// subscribe holds host's stream open until ctx ends: subscribe, and on a break
// wait and subscribe again, the wait doubling per failure up to StreamBackoffMax
// and starting over once a subscription is accepted.
func (d *door) subscribe(ctx context.Context, host string) {
	backoff := d.cfg.StreamBackoff
	for {
		var (
			resyncs  sync.WaitGroup
			accepted atomic.Bool
		)
		conn, cancel := context.WithCancel(ctx)
		err := d.streams.Stream(conn, host, func() {
			accepted.Store(true)
			resyncs.Add(1)
			go func() {
				defer resyncs.Done()
				d.resync(conn, host)
			}()
		}, func(p Push, err error) {
			if err != nil {
				d.log.Infof("stream %s: refused a claim: %v", host, err)
				return
			}
			d.streamed(ctx, host, p)
		})
		cancel()
		resyncs.Wait()
		if ctx.Err() != nil {
			return
		}
		if accepted.Load() {
			backoff = d.cfg.StreamBackoff
		}
		d.log.Infof("stream %s: %v; subscribing again in %s", host, err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, d.cfg.StreamBackoffMax)
	}
}

// resync compares heads now and every StreamResync until the subscription ends.
func (d *door) resync(ctx context.Context, host string) {
	tick := time.NewTicker(d.cfg.StreamResync)
	defer tick.Stop()
	for {
		d.reconcile(ctx, host)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// reconcile hands plm the branch heads of every proven repository on host. A
// repository whose heads cannot be read is logged and skipped, so one cannot hide
// the others.
func (d *door) reconcile(ctx context.Context, host string) {
	repos, err := proven(ctx, d.links)
	if err != nil {
		d.log.Infof("stream %s: listing proven repositories: %v", host, err)
		return
	}
	seen := make(map[string]bool, len(repos))
	for _, spelling := range repos {
		key, err := repokey.Parse("https://" + spelling)
		if err != nil || key.Host != host || seen[key.String()] {
			continue
		}
		seen[key.String()] = true
		heads, err := d.streams.Heads(ctx, key.String())
		if err != nil {
			d.log.Infof("stream %s: reading the heads of %s: %v", host, key, err)
			continue
		}
		for _, p := range heads {
			d.streamed(ctx, host, p)
		}
	}
}

// streamed is a push from a feed handed to plm as a verified delivery's is; plm's
// policy decides whether it builds.
func (d *door) streamed(ctx context.Context, host string, p Push) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.CallTimeout)
	defer cancel()
	jobID, err := d.queue.Enqueue(ctx, p.Repository, p.Ref, p.Commit)
	if err != nil {
		d.log.Infof("stream %s: plm took no %s %s %s: %v", host, p.Repository, p.Ref, p.Commit, err)
		return
	}
	d.log.Infof("stream %s queued job %s for %s %s", host, jobID, p.Repository, p.Ref)
}
