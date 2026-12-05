package engine

import (
	"net/http"
	"testing"
	"time"

	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"

	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
)

func newBits(t *testing.T) (*fakeRuntime, Pool) {
	t.Helper()
	rt := &fakeRuntime{name: "oci"}
	pool, err := invoke.NewPool(invoke.WithRuntime(rt))
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })
	return rt, pool
}

func TestNewOpensNothing(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	_, pool := newBits(t)

	s, err := New(newHost(t, mn), Config{},
		WithManifests(&countingManifests{}), WithPool(pool))
	require.NoError(t, err)
	require.Nil(t, s.serving)
	require.NoError(t, s.Close())
}

func TestNewRefusesWhatItCannotWorkWithout(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := newHost(t, mn)
	_, pool := newBits(t)

	_, err := New(nil, Config{}, WithManifests(&countingManifests{}), WithPool(pool))
	require.ErrorIs(t, err, ErrNoHost, "a service that can invent its own identity starts two ways")

	_, err = New(h, Config{}, WithPool(pool))
	require.ErrorIs(t, err, ErrNoManifests)

	_, err = New(h, Config{}, WithManifests(&countingManifests{}))
	require.ErrorIs(t, err, ErrNoPool)

	// A nil handed to an option is caught by the option, so the message names
	// the setting rather than surfacing later as a missing dependency.
	for _, opt := range []Option{
		WithManifests(nil), WithPool(nil), WithClock(nil), WithArtifacts(nil),
	} {
		_, err := New(h, Config{}, WithManifests(&countingManifests{}), WithPool(pool), opt)
		require.Error(t, err)
	}
}

func TestTheConfigRefusesNumbersThatMeanNothing(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	h := newHost(t, mn)
	_, pool := newBits(t)

	for _, cfg := range []Config{
		{PointerTTL: -time.Second},
		{MaxProjects: -1},
	} {
		_, err := New(h, cfg, WithManifests(&countingManifests{}), WithPool(pool))
		require.Error(t, err, "%+v", cfg)
	}

	// And the defaults are applied rather than left zero.
	s, err := New(h, Config{}, WithManifests(&countingManifests{}), WithPool(pool))
	require.NoError(t, err)
	require.Equal(t, DefaultPointerTTL, s.cfg.PointerTTL)
	require.Equal(t, DefaultMaxProjects, s.cfg.MaxProjects)
	require.NoError(t, s.Close())
}

func TestServerOptionsReachListen(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	_, pool := newBits(t)

	s, err := New(newHost(t, mn), Config{},
		WithManifests(&countingManifests{}), WithPool(pool),
		WithServerOptions(rpc.WithHTTPServer(func(hs *http.Server) { hs.Handler = http.NotFoundHandler() })))
	require.NoError(t, err)

	// rpc.Listen owns http.Server.Handler and refuses an option that sets it,
	// which is how this test knows the option was not dropped on the floor.
	require.ErrorIs(t, s.Start(t.Context()), rpc.ErrServerFieldOwned)
	require.NoError(t, s.Close())
}

func TestTheLifecycleIsNotForgiving(t *testing.T) {
	h := newHarness(t)

	require.Error(t, h.Worker.Start(t.Context()), "a second listener is an error, not a leak")
	require.NoError(t, h.Worker.Close())
	require.NoError(t, h.Worker.Close(), "close is idempotent")
	require.Error(t, h.Worker.Start(t.Context()), "a closed worker does not start again")
}

func TestTheProtocolIsDerived(t *testing.T) {
	require.Equal(t, "/tau/worker/v1", string(Protocol))
	require.Equal(t, Protocol, Descriptor.Protocol)
	require.False(t, Descriptor.Public,
		"a request from the internet arrives through a gateway, which is what decides what may be reached")
}

func TestTheTierIsThePackages(t *testing.T) {
	for kind, typ := range map[string]string{"service": "oci", "function": "warp", "worker": "oci"} {
		got, err := runtimeOf(kind, specs.Package{Name: "p", Type: typ})
		require.NoError(t, err)
		require.Equal(t, typ, got, "%s runs its package's type", kind)
	}

	_, err := runtimeOf("function", specs.Package{Name: "p", Type: "oci"})
	require.ErrorIs(t, err, ErrNoRuntime, "a function does not run an image")
	require.ErrorContains(t, err, `the package p is of type "oci"`)

	_, err = runtimeOf("cache", specs.Package{Name: "p", Type: "wasm"})
	require.ErrorIs(t, err, ErrNoRuntime, "nothing runs a cache")
}

func TestHeadersSurviveTheRoundTrip(t *testing.T) {
	h := newHarness(t)

	res, err := h.Client.Invoke(t.Context(), connect.NewRequest(&workerv1.InvokeRequest{
		Target: target("service", "api"),
		Method: "POST",
		Path:   "/checkout",
		Headers: map[string]*workerv1.Headers{
			"Accept": {Values: []string{"application/json", "text/plain"}},
		},
		Body: []byte("an order"),
	}))
	require.NoError(t, err)
	require.Equal(t, []string{"/checkout"}, res.Msg.GetHeaders()["X-Path"].GetValues())

	require.Nil(t, fromWire(nil), "no headers is nil rather than an empty map")
	require.Nil(t, toWire(nil))
	require.Equal(t,
		map[string][]string{"Accept": {"application/json", "text/plain"}},
		fromWire(map[string]*workerv1.Headers{"Accept": {Values: []string{"application/json", "text/plain"}}}))
}

func TestOnlyEnvironmentVariablesAreHandedOverAsEnvironment(t *testing.T) {
	env := envOf(specs.ReadWorkloadBlock(authored(t, specs.KindService, "package:\n    name: code\nexecution:\n    memory: 32MB\nscale:\n    min: 1\n    max: 1\nvariables:\n"+
		"    LOG_LEVEL:\n        as: env\n        value: info\n"+
		"    CERT:\n        as: file\n        value: -----BEGIN\n", "/package/code.yaml", "warp:\n    language: javascript\n    entry: worker.js\n")).Variables)
	require.Equal(t, map[string]string{"LOG_LEVEL": "info"}, env)

	// No variables at all is nil rather than an empty map, so a spec with no
	// environment says so.
	require.Nil(t, envOf(nil))
}
