package forge

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/git"
	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/pkg/rendezvous"
	"github.com/taubyte/tau/services/auth/orgs"
)

// heads.go finds the pushes nothing delivered (D55, D71): each proven link's branch
// heads are read with its deploy key, now and then, and a head that moved is handed
// to plm, whose job id makes a head it has already seen the same job. It is also
// how a git host with neither a webhook nor a feed is watched at all. A key the host
// turns away is said to auth, and so is one that reads again.
//
// Each repository is read by one forge node, by rendezvous over the forge nodes
// discovery finds: while two nodes see different networks, a repository is read twice
// or skipped for a round. What a node has read it keeps in memory only; one that
// starts hands plm every head once.

// link is one repository linked to one project: each link reads with its own key.
type link struct{ project, repository string }

// watched is one link's heads as this node last read them, and when it reads them
// again: HeadsEvery after a read that found a head moved, the wait doubling after
// each that found none, up to HeadsEveryMax.
type watched struct {
	heads map[string]string
	every time.Duration
	next  time.Time
}

// due is a link to read this round, and whether auth has its key refused.
type due struct {
	link
	refused bool
	w       *watched
}

// watch reads the links' heads until ctx ends, a round every HeadsEvery.
func (d *door) watch(ctx context.Context) {
	state := map[link]*watched{}
	tick := time.NewTicker(d.cfg.HeadsEvery)
	defer tick.Stop()
	for {
		d.round(ctx, state)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// round reads every link this node reads whose wait is over, HeadsReaders at once,
// and forgets the links it no longer reads.
func (d *door) round(ctx context.Context, state map[link]*watched) {
	ls, err := d.links.Linked(ctx, "", "")
	if err != nil {
		d.log.Infof("heads: listing the links: %v", err)
		return
	}
	self, peers := d.network.Self(), d.network.Peers()
	now := d.clock.Now()
	read := make(map[link]bool, len(ls))
	var todo []due
	for _, l := range ls {
		k := link{l.GetProject(), l.GetRepository()}
		if l.GetProvenUnix() == 0 || read[k] || !rendezvous.Holds(k.repository, peers, 1, self) {
			continue
		}
		read[k] = true
		w := state[k]
		if w == nil {
			w = &watched{every: d.cfg.HeadsEvery}
			state[k] = w
		}
		if !now.Before(w.next) {
			todo = append(todo, due{link: k, refused: l.GetKeyRefusedUnix() != 0, w: w})
		}
	}
	for k := range state {
		if !read[k] {
			delete(state, k)
		}
	}

	work := make(chan due)
	var readers sync.WaitGroup
	for range min(d.cfg.HeadsReaders, len(todo)) {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for r := range work {
				d.readHeads(ctx, r)
			}
		}()
	}
	for _, r := range todo {
		work <- r
	}
	close(work)
	readers.Wait()
}

// readHeads reads one link's heads, hands plm each that moved, and says to auth
// whether its key was refused when that changed.
func (d *door) readHeads(ctx context.Context, r due) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.CallTimeout)
	defer cancel()
	moved := false
	defer func() { r.w.wait(d.clock.Now(), moved, d.cfg) }()

	creds, err := d.links.Of(ctx, r.project, r.repository)
	switch {
	case errors.Is(err, orgs.ErrNoCredentials), connect.CodeOf(err) == connect.CodeNotFound:
		return
	case err != nil:
		d.log.Infof("heads: reading %s's deploy key in %s: %v", r.repository, r.project, err)
		return
	}
	if creds.GetDeployKey() == "" {
		// A host with no deploy keys (Gerrit) is followed by its feed alone.
		return
	}
	key, err := repokey.Parse("https://" + r.repository)
	if err != nil {
		d.log.Infof("heads: %q names no repository: %v", r.repository, err)
		return
	}
	heads, err := d.reader.Heads(ctx, key, creds.GetDeployKey())
	refused := git.Refused(err)
	if err != nil && !refused {
		d.log.Infof("heads: reading %s: %v", r.repository, err)
		return
	}
	if refused != r.refused {
		if kerr := d.links.KeyRead(ctx, r.project, r.repository, refused); kerr != nil {
			d.log.Infof("heads: telling auth %s's key in %s refused=%t: %v", r.repository, r.project, refused, kerr)
		}
	}
	if refused {
		d.log.Infof("heads: %s refuses the deploy key of %s: %v", r.repository, r.project, err)
		return
	}
	moved = d.handOn(ctx, r.w, heads)
}

// handOn hands plm each head that moved since w was read, and keeps each one plm
// answered for good; one it could not take is handed again next time, and a branch
// gone is forgotten. It reports whether any moved.
func (d *door) handOn(ctx context.Context, w *watched, heads []Push) bool {
	held := make(map[string]string, len(heads))
	for _, p := range heads {
		if commit, ok := w.heads[p.Ref]; ok {
			held[p.Ref] = commit
		}
	}
	w.heads = held
	moved := false
	for _, p := range heads {
		if w.heads[p.Ref] == p.Commit {
			continue
		}
		moved = true
		jobID, err := d.queue.Enqueue(ctx, p.Repository, p.Ref, p.Commit)
		switch {
		case err == nil:
			d.log.Infof("heads: queued job %s for %s %s", jobID, p.Repository, p.Ref)
		case refusedForGood(err):
			d.log.Infof("heads: plm builds no %s %s %s: %v", p.Repository, p.Ref, p.Commit, err)
		default:
			d.log.Infof("heads: plm took no %s %s %s yet: %v", p.Repository, p.Ref, p.Commit, err)
			continue
		}
		w.heads[p.Ref] = p.Commit
	}
	return moved
}

// wait sets when w is read next: soon after a head moved, later after each read
// that found none.
func (w *watched) wait(now time.Time, moved bool, cfg Config) {
	if moved {
		w.every = cfg.HeadsEvery
	} else {
		w.every = min(2*w.every, cfg.HeadsEveryMax)
	}
	w.next = now.Add(w.every)
}
