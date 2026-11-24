package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
)

func TestAnUnheldDeploymentHasNoSubscribers(t *testing.T) {
	h := newHarness(t)
	require.Empty(t, h.Worker.Subscribers(t.Context()))
}

func TestASubscriberIsFoundWithItsStreamsEngine(t *testing.T) {
	h := newHarness(t)
	holding(t, h, "function", "checkout")

	subs := h.Worker.Subscribers(t.Context())
	require.Len(t, subs, 1, "notify is the fixture's one subscriber")
	got := subs[0]

	require.Equal(t, "notify", got.Target.Name)
	require.Equal(t, []string{"shop"}, got.Target.Scope)
	require.NotEmpty(t, got.ID)
	require.Equal(t, "orders", got.Stream.Label)
	require.Equal(t, "/", got.Path, "a wasm subscriber declares no path and is called at the root")
	require.True(t, got.Stream.Allows(subscribeOp))
	require.Equal(t, specs.StreamEngineDistributed, got.Stream.Settings[specs.StreamKeyEngine])
	require.Equal(t, "orders", got.Stream.Settings[specs.StreamKeyName])
	require.Empty(t, got.Stream.Refused)

	// What a publish asks: the subscribers of one handle, the same slice while the
	// deployment's object is the same.
	of, err := h.Worker.SubscribersOf(t.Context(), got.Stream.Handle)
	require.NoError(t, err)
	require.Equal(t, subs, of)
	again, err := h.Worker.SubscribersOf(t.Context(), got.Stream.Handle)
	require.NoError(t, err)
	require.Same(t, &of[0], &again[0], "worked out once per object")
}

func TestAStreamNobodySubscribesToHasNoSubscribers(t *testing.T) {
	h := newHarness(t)
	holding(t, h, "function", "checkout")

	of, err := h.Worker.SubscribersOf(t.Context(), "shop/prod/QmNobodyListens")
	require.NoError(t, err)
	require.Empty(t, of)
}

func TestSubscribersOfAnUnknownDeploymentIsAnError(t *testing.T) {
	h := newHarness(t)
	_, err := h.Worker.SubscribersOf(t.Context(), "nowhere/prod/QmX")
	require.Error(t, err)
}

func TestAKafkaStreamCarriesWhatAConsumerNeeds(t *testing.T) {
	r := authored(t, streamKind, "kafka:\n    host: b:9092\n    tls: require\n    sasl: plain\n    credentials:\n        name: creds\n        namespace: /\n",
		"/secret/creds.yaml", "rotation: 720h\n")
	creds := specs.ReadStream(r).Credentials
	require.NotEmpty(t, creds.Name)
	require.Equal(t, map[string]string{
		specs.StreamKeyEngine: "kafka", specs.StreamKeyName: "it", specs.StreamKeyHost: "b:9092",
		specs.StreamKeyTls: "require", specs.StreamKeySasl: "plain",
		specs.StreamCredentialsKeyName: creds.Name, specs.StreamCredentialsKeyNamespace: creds.Namespace,
	}, streamSettings(r))
}

func TestAWorkloadsNameCarriesItsNamespaces(t *testing.T) {
	h := newHarness(t)

	// An id is derived from the bare name, so the namespace chain is what keeps two
	// workloads of one name apart wherever a spec is keyed by its name.
	nested, err := h.Worker.Resolve(t.Context(), Target{Project: "shop", Environment: "prod", Scope: []string{"shop"}, Kind: "function", Name: "notify"})
	require.NoError(t, err)
	require.Regexp(t, `^shop/prod/shop/function/[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`, nested.Name)

	root, err := h.Worker.Resolve(t.Context(), Target{Project: "shop", Environment: "prod", Kind: "function", Name: "checkout"})
	require.NoError(t, err)
	require.Regexp(t, `^shop/prod/function/[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`, root.Name)

	// Where it lives, not who asked: the root's checkout reached from a namespace.
	reached, err := h.Worker.Resolve(t.Context(), Target{Project: "shop", Environment: "prod", Scope: []string{"shop"}, Kind: "function", Name: "checkout"})
	require.NoError(t, err)
	require.Equal(t, root.Name, reached.Name)
}
