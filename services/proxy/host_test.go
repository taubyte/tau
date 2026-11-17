package proxy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

func TestAProxyStartsFromItsNodeAndServesWhatItsRegionDeploys(t *testing.T) {
	c := newCloud(t, servable(), &workers{})
	c.place(t, servable())
	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 10*time.Millisecond, "the sweep Start runs binds what its region deploys")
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
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.Zero(t, s.Sweep(ctx), "with no manifests to list its region from, it serves nothing")

	broken := servicetest.New(t, peertest.Net(t))
	broken.Configure(Name, func(any) error { return errors.New("no such key") })
	_, err = New(broken.For(t, Name))
	require.ErrorContains(t, err, "no such key")
}
