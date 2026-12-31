//go:build dreaming

package dream_test

import (
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	storageService "github.com/taubyte/tau/services/storage"

	"github.com/stretchr/testify/require"

	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

// A whole pipeline built from projects/with/workflow. A workflow lowers (one queue
// and driver per step, a dead-letter queue at the end), so this shows what tcc
// produces runs. Each function's package is built by the cloud; the drivers'
// builtin sources ship with the runtime.

func TestAWorkflowRunsEndToEnd(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Services:  []string{service.Manifests, service.Worker, service.CM, service.Primitives, service.Placement, storageService.Descriptor.Name, service.Registry, service.PLM, service.Builder, service.Auth},
		Container: containers.Docker,
	})
	require.NoError(t, err)
	defer u.Close()

	pids := u.Pids()
	require.NotEmpty(t, pids)

	n := nodeOf(t, u, pids[0])
	r := publish(t, u, pids[:1], deployed{name: "with/workflow"})[0]

	// The deployment must be held before anything drains: a node drains the queues of
	// what it serves.
	producer := r.function("checkout")
	spec, err := n.Worker().Resolve(t.Context(), producer)
	require.NoError(t, err)

	// The start grant carries where a start lands, off the workflow's own entry
	// record — so this test names no step.
	var start invoke.Grant
	for _, g := range spec.Reaches {
		if g.Kind == "workflow" {
			start = g
		}
	}
	require.NotEmpty(t, start.Settings["entry/start/handle"], "the composer resolved no entry point")

	// A workload starts it through the vocabulary's host function. Retried, since queue
	// consensus forms in the background; a start asked again is the run the first began.
	var last string
	started := func() bool {
		res, err := n.Worker().Invoke(t.Context(), producer, &invoke.Request{
			Method: "POST", Path: "/start/checkout/order-1", Body: []byte("an order"),
		})
		if err != nil {
			last = err.Error()
			return false
		}
		last = string(res.Body)
		return res.Status == 204
	}
	require.Eventually(t, started, formingBudget, time.Second, "the run could never be started: %s", &lastOf{&last})

	// The pipeline runs itself: reserve invokes reserve-stock, settle waits its 30s,
	// charge invokes charge-card.
	steps := map[string]string{}
	for _, step := range []string{"reserve", "settle", "charge"} {
		steps["checkout-"+step] = handleOf(t, n, r.project, "checkout-"+step)
	}

	// A QUEUE NOTHING HAS OPENED HOLDS NOTHING, which is what `ok` reports: the
	// dispatcher opens a step's queue the first time it drains it, so an
	// unopened one is a step no item has reached.
	depth := func(handle string) int {
		ready, claimed, ok := n.QueueDepth(handle)
		if !ok {
			return 0
		}
		return ready + claimed
	}

	// The run reaches the last step, waiting out settle's real 30s delay.
	finishing := func(seen *[]string) func() bool {
		return func() bool {
			for name, handle := range steps {
				if depth(handle) > 0 {
					*seen = append(*seen, name)
				}
			}
			return depth(steps["checkout-charge"]) == 0 && len(*seen) > 0 &&
				depth(steps["checkout-reserve"]) == 0 && depth(steps["checkout-settle"]) == 0
		}
	}
	var seen []string
	require.Eventually(t, finishing(&seen), 180*time.Second, time.Second, "the run never finished; it was seen in %v", &seenSteps{&seen})

	// Settle is observed because its 30s delay holds the item longer than the poll.
	require.Contains(t, seen, "checkout-settle", "the run never reached the step that waits")

	// The id started again once its run finished is a run of its own, through every
	// step: settle holds it again rather than taking it for the run it finished. The
	// first start's window closed while settle waited out its 30s.
	require.Eventually(t, started, formingBudget, time.Second, "the run could never be started again: %s", &lastOf{&last})
	var again []string
	require.Eventually(t, finishing(&again), 180*time.Second, time.Second, "the second run never finished; it was seen in %v", &seenSteps{&again})
	require.Contains(t, again, "checkout-settle", "the second run stopped before the step that waits: half a run")

	// charge drains as soon as it is claimed, so it is never seen holding anything; the
	// settle queue emptying with nothing buried shows the run reached it.

	// Nothing reached the dead letter: the queue was never opened, so nothing was ever
	// buried.
	ready, claimed, ok := n.QueueDepth(deadLetterOf(t, n, r.project))
	require.True(t, ok, "this node cannot read what was buried")
	require.Zero(t, ready+claimed, "a step gave up and the run was buried")
}

// handleOf is the handle a workflow's produced queue opens under, resolved through
// the read path (queues live at `workflow/<id>/queue/<name>`). It fails the test
// rather than assembling a handle, which would name nothing and read as empty.
func handleOf(t *testing.T, n *nodeDream.Node, project, step string) string {
	t.Helper()

	spec, err := n.Worker().Resolve(t.Context(), specs.Address{
		Project: project, Environment: "prod", Scope: []string{"checkout"},
		Kind: "function", Name: step,
	})
	require.NoError(t, err, "no driver for %s", step)

	for _, g := range spec.Reaches {
		if g.Kind == "sync" && g.Label == step {
			return g.Handle
		}
	}
	t.Fatalf("%s receives from no queue of its own name", step)
	return ""
}

// deadLetterOf is where a run stops when a step gives up. It has NO consumer by
// design, so it is named by the step that routes into it rather than resolved
// as a driver of its own.
func deadLetterOf(t *testing.T, n *nodeDream.Node, project string) string {
	t.Helper()

	spec, err := n.Worker().Resolve(t.Context(), specs.Address{
		Project: project, Environment: "prod", Scope: []string{"checkout"},
		Kind: "function", Name: "checkout-charge",
	})
	require.NoError(t, err)

	for _, g := range spec.Reaches {
		if dead := g.Settings[specs.SyncQueueKeyDeadLetter]; g.Kind == "sync" && dead != "" {
			return specs.Handle(project, "prod", dead)
		}
	}
	t.Fatal("no step routes into a dead letter")
	return ""
}

// seenSteps renders which steps the run was observed in, at the moment an
// assertion gives up rather than at the moment it was written.
type seenSteps struct{ of *[]string }

func (s *seenSteps) String() string {
	shown := map[string]bool{}
	var out []string
	for _, name := range *s.of {
		if !shown[name] {
			shown[name] = true
			out = append(out, name)
		}
	}
	return strings.Join(out, " ")
}
