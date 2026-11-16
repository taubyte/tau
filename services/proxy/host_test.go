package proxy

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

func TestAProxyStartsFromItsNodeAndServesWhatTheWorkerHolds(t *testing.T) {
	held := &deployments{}
	held.set(pgwire())
	s, _ := newCloud(t, servable(), &workers{}).proxy(t, Config{CloudFqdn: "tau.example.io"}, held)

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 10*time.Millisecond, "the sweep Start runs binds what the worker holds")
	sock := s.Serving()[0]
	require.True(t, strings.HasSuffix(sock.Host, ".tau.example.io"), "named in the cloud's zone, got %q", sock.Host)

	require.NoError(t, s.Close())
	require.Empty(t, s.Serving(), "closing stops the sweep and lets go of every socket")
	require.NoError(t, s.Close(), "close is idempotent")
}

// A proxy starts with nothing else on the network: its projects are read from
// manifests and its connections forwarded on placement's advice when they are asked
// for. It refuses only a section it cannot read.
func TestAProxyStartsWithNothingElseOnTheNetwork(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	s, err := New(in.For(t, Name))
	require.NoError(t, err)
	in.Start(t, Name, s)
	require.Zero(t, s.Sweep(t.Context()), "with no worker beside it, it holds nothing to serve")

	broken := servicetest.New(t, peertest.Net(t))
	broken.Configure(Name, func(any) error { return errors.New("no such key") })
	_, err = New(broken.For(t, Name))
	require.ErrorContains(t, err, "no such key")
}
