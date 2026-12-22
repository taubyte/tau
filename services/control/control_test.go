package control

import (
	"crypto/tls"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	cm "github.com/taubyte/tau/services/cm/client"
)

func TestControlStartsFromItsInstance(t *testing.T) {
	h := started(t, peertest.Net(t), Config{})
	require.Equal(t, Descriptor, h.srv.Descriptor())
	require.True(t, Descriptor.Public, "clients reach it over HTTP")
	require.Equal(t, service.Control, Descriptor.Name)
	require.ErrorContains(t, h.srv.Start(t.Context()), "already started")

	// IT IS FOUND BY ITS PROTOCOL, which dns names control.tau.<cloud> after.
	host := servicetest.As(h.in, Descriptor.Name)
	require.Contains(t, host.Peer().Host().Mux().Protocols(), Protocol)
	local, ok := host.Local(Protocol)
	require.True(t, ok)
	require.Equal(t, h.srv, local)

	// A cloud that issues no certificate answers no handshake for its name.
	_, err := h.srv.(service.Public).Certificate(&tls.ClientHelloInfo{ServerName: "control.tau.example"})
	require.ErrorIs(t, err, cm.ErrIssuesNone)
}

func TestControlClosesWhatItOpened(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	s, err := New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	require.NoError(t, s.Close(), "made and never started")

	s, err = New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))
	require.NoError(t, s.Close())
}

func TestControlRefusesASectionItCannotRead(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	refused := errors.New("no section here")
	in.Configure(Descriptor.Name, func(any) error { return refused })
	_, err := New(in.For(t, Descriptor.Name))
	require.ErrorIs(t, err, refused)

	in.Configure(Descriptor.Name, configured(Config{CallTimeout: -time.Second}))
	_, err = New(in.For(t, Descriptor.Name))
	require.ErrorContains(t, err, "callTimeout")

	// Its section reads, and the cloud's does not.
	in.Configure(Descriptor.Name, func(into any) error {
		if _, ok := into.(*cm.HostConfig); ok {
			return refused
		}
		return nil
	})
	s, err := New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.ErrorIs(t, s.Start(t.Context()), refused)
}

func TestAConfigIsLimitedUnlessItSaysOtherwise(t *testing.T) {
	c, err := Config{}.withDefaults()
	require.NoError(t, err)
	require.Equal(t, Config{CallTimeout: DefaultCallTimeout, CallerRate: DefaultCallerRate, NodeRate: DefaultNodeRate}, c)

	c, err = Config{CallTimeout: time.Second, CallerRate: Rate{PerMinute: 5}, NodeRate: Rate{PerMinute: 10, Burst: 20}}.withDefaults()
	require.NoError(t, err)
	require.Equal(t, Rate{PerMinute: 5, Burst: 5}, c.CallerRate, "a burst left out is a minute's worth")
	require.Equal(t, Rate{PerMinute: 10, Burst: 20}, c.NodeRate)
	require.Equal(t, time.Second, c.CallTimeout)

	for name, bad := range map[string]Config{
		"callerRate": {CallerRate: Rate{PerMinute: -1}},
		"nodeRate":   {NodeRate: Rate{Burst: -1}},
	} {
		_, err := bad.withDefaults()
		require.ErrorContains(t, err, name)
	}
	_, err = Config{CallerRate: Rate{Burst: 5}}.withDefaults()
	require.ErrorContains(t, err, "never refills")
}
