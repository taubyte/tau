package forge

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
)

// maxHookIDLength bounds the one caller-chosen string this route puts in a map.
// The path names a project id, and nothing legitimate is long; the cache and the
// rate limiter are both keyed by it.
const maxHookIDLength = 256

// handleWebhook is POST /hook/{projectId}, its checks ordered by what each costs
// and may know:
//
//	nothing is believed          -> the path, the method, the encoding, the size
//	the cloud is asked           -> only after the rate limits
//	the bytes are authenticated  -> only after the secret
//	the bytes are interpreted    -> only after the signature
//	a pending link is proven     -> only by a delivery its own hook signed
//	a relink is proven           -> only by a delivery its new hook signed
//	plm is handed the push       -> only after the hook binds the repository
//
// No delivery-id replay cache: plm's Enqueue is idempotent on (repository, ref,
// commit) and the rate limits bound a replay's cost.
func (d *door) handleWebhook(w http.ResponseWriter, r *http.Request) {
	// The project id comes from the path only: the body is not believed until it
	// verifies, which needs the project's secret.
	project := r.PathValue("projectId")
	if project == "" || len(project) > maxHookIDLength {
		respond(w, errDenied)
		return
	}

	// JSON only: every hook this cloud registers asks for it, so no second parser for
	// a stranger's bytes. Which header names the event is the git host's, so a ping
	// is told apart only after verification.
	if !isJSON(r.Header.Get("Content-Type")) {
		respond(w, problem(http.StatusUnsupportedMediaType, "expected application/json"))
		return
	}

	// Both rate limits come before the lookup, the global one first since it gates
	// the per-hook map insert.
	if !d.globalHooks.allow() || !d.hookBuckets.allow(project) {
		respond(w, tooManyRequests(d.cfg.HookRate.Per))
		return
	}

	// Bounded before the first read and read once; the same bytes are verified and
	// parsed.
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, d.cfg.MaxBodyBytes))
	if err != nil {
		respond(w, problem(http.StatusRequestEntityTooLarge, "payload too large"))
		return
	}

	// An absent hook and a bad signature get the same answer, the reason only in the
	// log, so a project id's linkage is not revealed. A failure to ask is a 503 so the
	// git host redelivers.
	look, err := d.cached.get(r.Context(), project)
	if err != nil {
		d.refuseLookup(w, project, err)
		return
	}
	if !d.usable(w, project, look.hook) {
		return
	}

	// Authenticated, then interpreted, by the forge serving the repository's host;
	// Verify also requires the push to be for one of the project's own repositories.
	push, err := d.deliveries.Verify(look.hook.accepting(d.clock.Now(), d.cfg.HookSecretGrace), r.Header, body)

	// A remembered hook that refuses a delivery is asked again once and the delivery
	// verified again: this is what makes rotation correct on every forge node. Only
	// a cached answer, only on ErrUnverified, never twice.
	if errors.Is(err, ErrUnverified) && look.cached {
		d.log.Infof("hook %s: %v; asking again in case the secret was rotated", project, err)
		look, err = d.cached.refresh(r.Context(), project, look.ticket)
		if err != nil {
			d.refuseLookup(w, project, err)
			return
		}
		if !d.usable(w, project, look.hook) {
			return
		}
		push, err = d.deliveries.Verify(look.hook.accepting(d.clock.Now(), d.cfg.HookSecretGrace), r.Header, body)
	}

	// A DELIVERY A RELINK'S NEW HOOK SIGNED IS HALF OF THE RELINK'S PROOF, as it is
	// of a link's: the link's own hook still delivers meanwhile, verified above.
	if relinks := look.hook.relinks(); errors.Is(err, ErrUnverified) && len(relinks.Repositories) > 0 {
		push, err = d.deliveries.Verify(relinks, r.Header, body)
		if genuine(err) {
			if refusal := d.prove(r.Context(), project, push.Repository, relinks.relinkOf(push.Repository)); refusal != nil {
				respond(w, refusal)
				return
			}
		}
	}

	// A DELIVERY ITS HOOK SIGNED IS HALF OF A LINK'S PROOF, whatever it is: the ping
	// a git host sends a new hook, or the first push when that ping was missed.
	if genuine(err) && look.hook.pending(push.Repository) {
		if refusal := d.prove(r.Context(), project, push.Repository, ""); refusal != nil {
			respond(w, refusal)
			return
		}
	}

	switch {
	case errors.Is(err, ErrNotAPush):
		accepted(w, "not a push event")
		return
	case errors.Is(err, ErrRefDeleted):
		respond(w, ignored("ref deleted"))
		return
	case errors.Is(err, ErrMalformed):
		d.log.Infof("hook %s: %v", project, err)
		respond(w, problem(http.StatusBadRequest, "malformed payload"))
		return
	case errors.Is(err, ErrUnverified):
		d.log.Infof("hook %s: delivery refused: %v", project, err)
		respond(w, errDenied)
		return
	case err != nil:
		d.log.Infof("hook %s cannot be verified here: %v", project, err)
		respond(w, errUnconfigured)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), d.cfg.CallTimeout)
	defer cancel()

	// WHICH PUSHES BUILD IS PLM'S: the refs it builds and the tenancy are its
	// policy, met in Enqueue whoever hands it a push.
	jobs, err := d.queue.Enqueue(ctx, push.event())
	if err != nil {
		d.log.Infof("hook %s: plm took no %s %s %s: %v", project, push.Repository, push.Ref, push.Commit, err)
		respond(w, err)
		return
	}

	// 202 and an empty body; the job ids go to the log.
	d.log.Infof("hook %s queued %s for %s %s", project, queued(jobs), push.Repository, push.Ref)
	accepted(w, "")
}

// isJSON reports whether a Content-Type names json, parameters and all.
func isJSON(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && mediaType == "application/json"
}

// refuseLookup answers a hook lookup that did not produce a hook: the uniform
// denial when the cloud said there is none, a 503 when it could not be asked.
func (d *door) refuseLookup(w http.ResponseWriter, project string, err error) {
	if absent(err) {
		d.log.Infof("hook %s: refused, no hook: %v", project, err)
		respond(w, errDenied)
		return
	}
	d.log.Infof("hook %s: lookup failed: %v", project, err)
	respond(w, errUnavailable)
}

// usable refuses a hook with no secret as a 500, never a skipped MAC.
func (d *door) usable(w http.ResponseWriter, project string, hook Hook) bool {
	if hook.signed() {
		return true
	}
	d.log.Infof("hook %s has no secret; refusing to accept an unauthenticated push", project)
	respond(w, errUnconfigured)
	return false
}
