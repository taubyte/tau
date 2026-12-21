package client

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
)

// saying is cm answering whatever a test sets.
type saying struct {
	mu     sync.Mutex
	region Region
	err    error
}

func (s *saying) set(r Region, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.region, s.err = r, err
}

func (s *saying) Settings(context.Context) (Region, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.region, s.err
}

// beside is an instance running cm, answering with src.
type beside struct {
	peer.Node
	*service.Served
}

func (b beside) Peer() peer.Node          { return b.Node }
func (beside) Running() []service.Running { return nil }
func (beside) Config(any) error           { return nil }
func (beside) Root() string               { return "" }
func (beside) Cloud() string              { return "keep-test" }
func (beside) Region() string             { return "" }
func (beside) Now() time.Time             { return time.Now() }

func reading(t *testing.T, mn *peer.Mocknet, src *saying, now *time.Time) (*Settings, libp2ppeer.ID) {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	h := beside{Node: p, Served: service.NewServed(p.Host(), nil)}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	mux := http.NewServeMux()
	Serve(mux, src)
	srv, err := rpc.Listen(t.Context(), p.Host(), Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	c := SettingsOn(h)
	c.now = func() time.Time { return *now }
	t.Cleanup(func() { c.Close() })
	return c, p.ID()
}

func TestAnAnswerIsKeptForRecheckThenAskedAgain(t *testing.T) {
	mn := peertest.Net(t)
	src := &saying{region: Region{StorageReplicas: 3}}
	now := time.Unix(1_700_000_000, 0)
	c, _ := reading(t, mn, src, &now)

	got, err := c.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, got.StorageReplicas)

	src.set(Region{StorageReplicas: 5}, nil)
	now = now.Add(Recheck - time.Second)
	got, err = c.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, 3, got.StorageReplicas, "an answer was asked again before it was Recheck old")

	now = now.Add(2 * time.Second)
	got, err = c.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, 5, got.StorageReplicas, "a change never reached the reader")
}

func TestAFailedAskKeepsTheLastAnswer(t *testing.T) {
	mn := peertest.Net(t)
	src := &saying{region: Region{StorageReplicas: 3}}
	now := time.Unix(1_700_000_000, 0)
	c, _ := reading(t, mn, src, &now)

	_, err := c.Settings(t.Context())
	require.NoError(t, err)

	src.set(Region{}, errors.New("cm went away"))
	now = now.Add(2 * Recheck)
	got, err := c.Settings(t.Context())
	require.NoError(t, err, "an outage made a reader forget what it had heard")
	require.Equal(t, 3, got.StorageReplicas)
}

// cm on the reader's own node is read through its client, over the route the node
// keeps to itself.
func TestCmOnTheSameNodeIsReadOverTheRouteToItself(t *testing.T) {
	mn := peertest.Net(t)
	now := time.Unix(1_700_000_000, 0)
	c, self := reading(t, mn, &saying{region: Region{StorageReplicas: 4}}, &now)

	got, err := c.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, 4, got.StorageReplicas)
	at, held := c.reach.At()
	require.True(t, held)
	require.Equal(t, self, at, "the cm on this node was not the one read")
}
