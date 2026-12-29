package worker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	manifests "github.com/taubyte/tau/services/manifests/client"
	primitivesService "github.com/taubyte/tau/services/primitives/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// The one program a workflow was missing: receive, invoke, hand on.

// stepConsumer is a driver as the worker resolves one.
func stepConsumer(sends bool) engine.Consumer {
	c := engine.Consumer{
		Target:  engine.Target{Project: "shop", Environment: "prod", Scope: []string{"checkout"}, Kind: "function", Name: "checkout-reserve"},
		Queue:   invoke.Grant{Kind: "sync", Label: "checkout-reserve", Handle: "shop/prod/" + reserveID, Ops: []string{"receive"}},
		Builtin: stepBuiltin,
		Invokes: []engine.Target{{Project: "shop", Environment: "prod", Kind: "function", Name: "reserve-stock"}},
	}
	if sends {
		c.Sends = []invoke.Grant{{Kind: "sync", Label: "checkout-charge", Handle: "shop/prod/" + chargeID, Ops: []string{"send"}}}
	}
	return c
}

func delivery(id string, body []byte) primitivesService.Delivery {
	return primitivesService.Delivery{ID: id, Data: body, Attempt: 1, Deadline: time.Now().Add(time.Minute)}
}

// The two queues the lowering gave the step.
const (
	reserveID = "673f49c5-b1f2-571e-928b-7338659813a8"
	chargeID  = "94821b08-158d-5386-9c06-54cd91341ab1"
)

// withStepFunction is a project holding the author's half of a step: the function the
// driver invokes and the two queues the lowering gave it, declared because the
// primitives service refuses undeclared resources.
func withStepFunction(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":                projectYAML,
		"/package/code.yaml":           codeYAML,
		"/function/reserve-stock.yaml": "id: 6dfadd7a-8f79-882d-b5d2-099f33c4c7d8\n" + runsCode,
		"/sync/checkout-reserve.yaml":  "id: " + reserveID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1m\n",
		"/sync/checkout-charge.yaml":   "id: " + chargeID + "\nqueue:\n    consensus: raft\n    visibility_timeout: 1m\n",
	})
}

// stepping is a node whose worker answers, and the dispatcher over it.
func stepping(t *testing.T, mn *taupeer.Mocknet, answers *answering) (*node, *dispatcher) {
	t.Helper()

	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker, Primitives}},
		WithRuntimes(answers), prebuilt(), byHand())

	n.Manifests().Publish(t, manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: withStepFunction(t),
	})

	// THIS NODE TAKES ITS OWN WORK, so discovery has to name its worker first;
	// asking before it does answers "no worker is ready to take this".
	findsItself(t, n)

	return n, &dispatcher{node: n.Service}
}

func TestAStepInvokesThenSends(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	n, d := stepping(t, mn, answers)

	require.NoError(t, d.runStep(t.Context(), stepConsumer(true), delivery("order-1", []byte("an order"))))

	seen := answers.seen()
	require.Len(t, seen, 1)
	require.Equal(t, "an order", string(seen[0].Body), "the item is what the function is given")
	require.Equal(t, []string{"checkout-reserve"}, seen[0].Headers[headerStep])
	require.Equal(t, []string{"1"}, seen[0].Headers[headerAttempts])

	// AND WHAT CAME BACK IS IN THE NEXT STEP'S QUEUE.
	ready, _, ok := n.QueueDepth("shop/prod/" + chargeID)
	require.True(t, ok)
	require.Equal(t, 1, ready)
}

func TestTheRunKeepsItsIdAcrossSteps(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	n, d := stepping(t, mn, answers)

	consumer := stepConsumer(true)
	require.NoError(t, d.runStep(t.Context(), consumer, delivery("order-1", []byte("x"))))
	require.NoError(t, d.runStep(t.Context(), consumer, delivery("order-1", []byte("x"))))

	ready, _, _ := n.QueueDepth("shop/prod/" + chargeID)
	require.Equal(t, 1, ready, "a redelivered step queued the same work twice")
}

// claimOne is the one item the queue to hands out now.
func claimOne(t *testing.T, n *node, to invoke.Grant) primitivesService.Delivery {
	t.Helper()
	claimed, err := n.syncs.Claim(t.Context(), to, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	return claimed[0]
}

// A step that handed its run on and stopped before acknowledging its own item is
// delivered again, and by then the next step may have finished the run.
func TestARedeliveredStepDoesNotRunTheNextStepAgain(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	n, d := stepping(t, mn, answers)

	consumer := stepConsumer(true)
	next := consumer.Sends[0]
	require.NoError(t, n.syncs.Send(t.Context(), consumer.Queue, "order-1", []byte("an order")))

	first := claimOne(t, n, consumer.Queue)
	require.NoError(t, d.runStep(t.Context(), consumer, first))

	require.NoError(t, n.syncs.Settle(t.Context(), next, claimOne(t, n, next), true))

	// Its own item comes back, as it does once a claim nobody acknowledged runs out.
	require.NoError(t, n.syncs.Settle(t.Context(), consumer.Queue, first, false))
	require.NoError(t, d.runStep(t.Context(), consumer, claimOne(t, n, consumer.Queue)))

	depth, err := n.syncs.Depth(t.Context(), next)
	require.NoError(t, err)
	require.Zero(t, depth.Ready+depth.Claimed, "the next step was handed the finished run again")
}

// A step hands its run on with the id, so the next step holds that run and no other.
func TestAStepHandsItsRunOn(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	n, d := stepping(t, mn, answers)

	consumer := stepConsumer(true)
	next := consumer.Sends[0]
	require.NoError(t, n.syncs.Start(t.Context(), consumer.Queue, "order-1", []byte("an order")))

	first := claimOne(t, n, consumer.Queue)
	require.NotZero(t, first.Run, "a start delivered no run")
	require.NoError(t, d.runStep(t.Context(), consumer, first))

	handed := claimOne(t, n, next)
	require.Equal(t, first.ID, handed.ID)
	require.Equal(t, first.Run, handed.Run, "the step handed its item on under another run")
}

func TestTheLastStepEndsTheRun(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	_, d := stepping(t, mn, answers)

	require.NoError(t, d.runStep(t.Context(), stepConsumer(false), delivery("order-1", []byte("x"))))
	require.Len(t, answers.seen(), 1)
}

func TestAFailedStepIsTheQueuesBusiness(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 500}
	n, d := stepping(t, mn, answers)

	err := d.runStep(t.Context(), stepConsumer(true), delivery("order-1", []byte("x")))
	require.Error(t, err)
	require.ErrorContains(t, err, "answered 500")

	ready, claimed, _ := n.QueueDepth("shop/prod/" + chargeID)
	require.Zero(t, ready+claimed, "nothing was handed on")
}

func TestAStepWhoseFunctionCannotRunFails(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", fail: true}
	_, d := stepping(t, mn, answers)

	require.Error(t, d.runStep(t.Context(), stepConsumer(true), delivery("order-1", []byte("x"))))
}

func TestAWaitOnlyStepHandsTheItemOn(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	n, d := stepping(t, mn, answers)

	consumer := stepConsumer(true)
	consumer.Invokes = nil

	require.NoError(t, d.runStep(t.Context(), consumer, delivery("order-1", []byte("carried"))))
	require.Empty(t, answers.seen(), "a step that waits invokes nothing")

	// AND WHAT IT CARRIES IS UNCHANGED: the run's state is the message.
	claimed, err := n.syncs.Claim(t.Context(), consumer.Sends[0], 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, "carried", string(claimed[0].Data))
}

func TestADriverWithNoTargetAndNoNextFails(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	_, d := stepping(t, mn, answers)

	consumer := stepConsumer(false)
	consumer.Invokes = nil

	require.ErrorIs(t, d.runStep(t.Context(), consumer, delivery("order-1", nil)), ErrNoStepTarget)
}

func TestTheDispatcherRunsTheStepBuiltin(t *testing.T) {
	mn := peertest.Net(t)
	answers := &answering{name: "wasm", status: 200}
	n, d := stepping(t, mn, answers)

	consumer := stepConsumer(true)
	require.NoError(t, n.syncs.Send(t.Context(), consumer.Queue, "order-1", []byte("an order")))

	claimed, err := n.syncs.Claim(t.Context(), consumer.Queue, 1)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	d.deliver(t.Context(), consumer, n.syncs, claimed[0])

	// The step's own function ran, and the driver was never started as a
	// workload: `checkout-reserve` is not a name the tier was asked for.
	seen := answers.seen()
	require.Len(t, seen, 1)
	require.Equal(t, []string{"checkout-reserve"}, seen[0].Headers[headerStep])

	depth, err := n.syncs.Depth(t.Context(), consumer.Queue)
	require.NoError(t, err)
	require.Zero(t, depth.Ready)
	require.Zero(t, depth.Claimed, "the delivery was acknowledged")
}
