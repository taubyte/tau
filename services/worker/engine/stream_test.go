package engine

import (
	"io"
	"net"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/specs"
	worker "github.com/taubyte/tau/services/worker/client"
)

// A connection across a real libp2p stream, answered by the worker's raw listener.

func dbTarget() worker.Callee {
	return worker.Callee{Address: specs.Address{Project: "shop", Environment: "prod", Kind: "service", Name: "db"}}
}

// exchanged is what one connection to port answered to sent, half-closed after it.
// A connection the network faulted may have broken anywhere, so the answer is the
// one a connection the network carried intact gave.
func exchanged(t *testing.T, h *harness, port string, sent string) string {
	t.Helper()
	c, from := newWorkerClientFrom(t, h, h.ServerHost)
	for {
		before := h.mn.Faulted(from.ID(), h.ServerHost.ID())
		answer, err := exchange(t, c, port, sent)
		if h.mn.Faulted(from.ID(), h.ServerHost.ID()) == before {
			require.NoError(t, err)
			return answer
		}
	}
}

func exchange(t *testing.T, c *worker.Client, port string, sent string) (string, error) {
	conn, err := c.Conn(t.Context(), dbTarget(), port)
	if err != nil {
		return "", err
	}
	defer conn.Close()

	if sent != "" {
		if _, err := conn.Write([]byte(sent)); err != nil {
			return "", err
		}
	}
	// Half-close then read, the shape of a query; a splice treating the first EOF as a
	// close would never deliver the answer.
	if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		return "", err
	}
	answer, err := io.ReadAll(conn)
	return string(answer), err
}

func TestAConnectionReachesAWorkload(t *testing.T) {
	h := newHarness(t)

	require.Equal(t, "PG:SELECT 1", exchanged(t, h, "pg", "select 1"),
		"the port it was told, and the bytes it was sent, both crossed")
}

func TestTheNamedPortTravels(t *testing.T) {
	h := newHarness(t)

	require.Equal(t, "ADMIN:", exchanged(t, h, "admin", ""))
}

func TestAMissingTargetIsNotWorthAnotherNode(t *testing.T) {
	h := newHarness(t)

	_, err := rpctest.Again(t, func() (net.Conn, error) {
		return newWorkerClient(t, h).Conn(t.Context(),
			worker.Callee{Address: specs.Address{Project: "shop", Environment: "prod", Kind: "service", Name: "ghost"}}, "pg")
	})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNoConnection)
	require.NotErrorIs(t, err, ErrUnreachableNode, "another node would say the same thing")
}

func TestAFailedDialIsWorthAnotherNode(t *testing.T) {
	h := newHarness(t)

	_, err := rpctest.Again(t, func() (net.Conn, error) {
		return newWorkerClient(t, h).Conn(t.Context(), dbTarget(), "nope")
	})
	require.Error(t, err)
	require.ErrorIs(t, err, ErrUnreachableNode)
}

func TestTheStreamProtocolIsItsOwn(t *testing.T) {
	require.NotEqual(t, Protocol, StreamProtocol)
	require.Contains(t, string(StreamProtocol), string(Protocol))
}
