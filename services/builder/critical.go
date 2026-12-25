package builder

import (
	"context"
	"fmt"
)

// A CRITICAL ZONE is a stretch of a run that a cancel cannot cut, for a step that
// must not stop halfway: publishing what the run made is one. A run enters one only
// while it is still wanted, and refuses every cancel until the step returns (Cancel),
// so its job settles as the run ends. The step runs on a context no cancel, deadline
// or caller of the run reaches, ended after builderclient.CriticalWithin instead: a
// zone always ends, and a run never lingers in one. The step must honour its context.

// critical runs step in a critical zone of h, saying it is doing doing to a cancel it
// refuses meanwhile. A zone inside a zone is the outer one.
func (r *Runs) critical(ctx context.Context, h *inHand, doing string, step func(context.Context) error) error {
	r.mu.Lock()
	if h.critical != "" {
		r.mu.Unlock()
		return step(ctx)
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return fmt.Errorf("builder: the run ended before %s: %w", doing, context.Cause(ctx))
	}
	h.critical = doing
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		h.critical = ""
		r.mu.Unlock()
	}()

	zone, stop := context.WithTimeoutCause(context.WithoutCancel(ctx), r.criticalWithin,
		fmt.Errorf("builder: %s took longer than %s", doing, r.criticalWithin))
	defer stop()
	return step(zone)
}

func (o *output) Critical(ctx context.Context, doing string, step func(context.Context) error) error {
	return o.runs.critical(ctx, o.hand, doing, step)
}
