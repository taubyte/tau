package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// channelGrant is what the composer writes onto a `dial`: the resolved server,
// not the name the author wrote. See services/worker's servedBy for where these
// keys come from and its own tests for what fills them.
func channelGrant() invoke.Grant {
	return invoke.Grant{
		Kind:   "channel",
		Label:  "reserve",
		Handle: "shop/prod/745a8d6f-2433-8180-891e-57c2d0abe63c",
		Ops:    []string{"dial"},
		Settings: map[string]string{
			"protocol":   "reserve",
			"serve/kind": "function",
			"serve/name": "/checkout",
		},
	}
}

func TestAChannelWithNoServerIsNoAnswer(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Worker}})
	c := &channels{node: n.Service}

	grant := channelGrant()
	grant.Settings = map[string]string{"protocol": "reserve"}

	_, err := c.Dial(t.Context(), grant, []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNoAnswer)
}

func TestAHandleThatNamesNoDeploymentIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Worker}})
	c := &channels{node: n.Service}

	grant := channelGrant()
	grant.Handle = "nonsense"

	_, err := c.Dial(t.Context(), grant, []byte("x"))
	require.Error(t, err)
	require.False(t, errors.Is(err, wasmtier.ErrNoAnswer), "this is not the far end's fault")
	require.Contains(t, err.Error(), "does not name a deployment")
}

func TestANodeThatCanReachNoWorkerAnswersNothing(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests}})
	require.Nil(t, n.worker, "this node runs none")
	require.Nil(t, n.workers, "and so places nothing")

	_, err := (&channels{node: n.Service}).Dial(t.Context(), channelGrant(), []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNoAnswer)
}

// dialingNode is a worker with no placement to ask and no other worker — so a
// dial goes to its own worker, the only workload it can reach — serving the
// fixture's checkout function.
func dialingNode(t *testing.T, mn *taupeer.Mocknet, answers *answering) *channels {
	t.Helper()
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}}, WithRuntimes(answers), prebuilt())
	n.Manifests().Publish(t, manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	return &channels{node: n.Service}
}

// dial is c's answer to a dial, sent again while the network failed it.
func dial(ctx context.Context, t *testing.T, c *channels, grant invoke.Grant, body []byte) ([]byte, error) {
	t.Helper()
	return rpctest.Again(t, func() ([]byte, error) { return c.Dial(ctx, grant, body) })
}

func TestAChannelToAFunctionIsItsAnswer(t *testing.T) {
	mn := peertest.Net(t)
	c := dialingNode(t, mn, &answering{name: "wasm", status: 200})

	got, err := dial(t.Context(), t, c, channelGrant(), []byte("x"))
	require.NoError(t, err)
	require.Equal(t, []byte("200"), got)
}

func TestAFailingServerIsAFailedChannel(t *testing.T) {
	mn := peertest.Net(t)
	c := dialingNode(t, mn, &answering{name: "wasm", status: 503})

	_, err := dial(t.Context(), t, c, channelGrant(), []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrChannelFailed)
	require.Contains(t, err.Error(), "503")
}

func TestAConnectedKindIsDialled(t *testing.T) {
	mn := peertest.Net(t)
	grant := channelGrant()
	grant.Settings["serve/kind"] = "service"
	grant.Settings["serve/name"] = "absent"

	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests}})
	_, err := (&channels{node: n.Service}).Dial(t.Context(), grant, []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNoAnswer)
	require.Contains(t, err.Error(), "service/absent")

	c := dialingNode(t, mn, &answering{name: "wasm", status: 200})
	_, err = dial(t.Context(), t, c, grant, []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNoAnswer)
	require.Contains(t, err.Error(), "service/absent")
	require.NotContains(t, err.Error(), "dialling")
}

func TestAFunctionNothingDeploysIsNoAnswer(t *testing.T) {
	mn := peertest.Net(t)
	c := dialingNode(t, mn, &answering{name: "wasm", status: 200})
	grant := channelGrant()
	grant.Settings["serve/name"] = "absent"

	_, err := dial(t.Context(), t, c, grant, []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNoAnswer)
}

func TestAPlacedDialToNothingIsNoAnswer(t *testing.T) {
	mn := peertest.Net(t)
	n, _ := consuming(t, mn, &answering{name: "wasm", status: 200}, compiled(t))
	require.NotNil(t, n.workers)
	grant := channelGrant()
	grant.Settings["serve/kind"] = "service"
	grant.Settings["serve/name"] = "absent"

	_, err := dial(t.Context(), t, &channels{node: n.Service}, grant, []byte("x"))
	require.ErrorIs(t, err, wasmtier.ErrNoAnswer)
}

// servedOnAPort is a project whose function dials a channel served on a container's
// named port.
func servedOnAPort(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":       projectYAML,
		"/package/code.yaml":  codeYAML,
		"/package/image.yaml": "id: " + imagePackageID + "\noci: {}\nsource:\n    image: traefik/whoami\n",
		"/function/dialer.yaml": "id: 40ab291f-fb7b-4aef-8e19-761371e6d45a\n" + runsCode +
			"channel:\n    reserve:\n        ops: [dial]\n",
		"/service/whoami.yaml": "id: 016a1c7b-5cd0-42b6-8c17-e012a1bce602\npackage: image\n" +
			"ports:\n    http:\n        number: 80\nexecution:\n    memory: 64MB\nscale:\n    min: 0\n    max: 1\n",
		"/channel/reserve.yaml": "id: cc52f1e2-5393-446c-b638-a9e37565ec9c\nprotocol: reserve\n" +
			"serve:\n    service:\n        name: whoami\n        port: http\n",
	})
}

// listening is a container tier whose instances listen on this machine.
type listening struct{}

func (listening) Name() string { return "oci" }

func (listening) Start(context.Context, invoke.Spec) (invoke.Instance, error) {
	return listener{}, nil
}

// listener is an instance whose every port reads until the dialer half-closes, then
// answers what it read, naming the port.
type listener struct{}

var errReachedOnPorts = errors.New("a container is reached on its ports")

func (listener) Serve(context.Context, *invoke.Request) (*invoke.Response, error) {
	return nil, errReachedOnPorts
}

func (listener) Close() error { return nil }

func (listener) Dial(ctx context.Context, port string) (net.Conn, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		defer ln.Close()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		read, err := io.ReadAll(conn)
		if err != nil {
			return
		}
		fmt.Fprintf(conn, "read to the end on %s: %s", port, read)
	}()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", ln.Addr().String())
	if err != nil {
		ln.Close()
	}
	return conn, err
}

// servingOnAPort is a node on mn serving servedOnAPort, and the grant its dialer
// dials the channel with.
func servingOnAPort(t *testing.T, mn *taupeer.Mocknet) (*node, invoke.Grant) {
	t.Helper()
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}}, withoutTiers(), WithRuntimes(listening{}), prebuilt())
	n.Manifests().Publish(t, manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: servedOnAPort(t),
	})

	spec, err := rpctest.Again(t, func() (invoke.Spec, error) {
		return n.Worker().Resolve(t.Context(), specs.Address{Project: "shop", Environment: "prod", Kind: specs.KindFunction, Name: "dialer"})
	})
	require.NoError(t, err)
	require.Len(t, spec.Reaches, 1)
	grant := spec.Reaches[0]
	require.True(t, grant.Connects(), "the channel is not served on a port: %v", grant.Settings)
	return n, grant
}

// readToTheEnd dials grant from n and requires the answer of a server that read
// the request to its end.
func readToTheEnd(t *testing.T, n *node, grant invoke.Grant) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got, err := dial(ctx, t, &channels{node: n.Service}, grant, []byte("GET /reserved HTTP/1.0\r\n\r\n"))
	require.NoError(t, err)
	require.Equal(t, "read to the end on http: GET /reserved HTTP/1.0\r\n\r\n", string(got))
}

// A CHANNEL SERVED ON A CONTAINER'S PORT is the bytes the dialer sent, on that
// socket, half-closed so a server reading to the end knows the request ended, and
// the dialer is answered with everything the server wrote back. The node reaches
// only its own worker, so the connection is the pool's own.
func TestAChannelServedOnAPortIsTheBytesOnItsSocket(t *testing.T) {
	n, grant := servingOnAPort(t, peertest.Net(t))
	n.workers = nil
	readToTheEnd(t, n, grant)
}

// A CHANNEL TO A PORT ON THIS NODE, placed, goes through the node's own worker over
// the connection the node opens to itself, and is half-closed there as over a
// stream to any other node.
func TestAPlacedChannelToAPortOnThisNodeIsHalfClosed(t *testing.T) {
	n, grant := servingOnAPort(t, peertest.Net(t))
	require.NotNil(t, n.workers)
	findsItself(t, n)
	readToTheEnd(t, n, grant)
}
