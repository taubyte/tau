package mock_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/cm/settings"
)

type node struct {
	peer.Node
	*service.Served
}

func (n node) Peer() peer.Node          { return n.Node }
func (node) Running() []service.Running { return nil }
func (node) Config(any) error           { return nil }
func (node) Root() string               { return "" }
func (node) Cloud() string              { return "mock-test" }
func (node) Region() string             { return "" }
func (node) Now() time.Time             { return time.Now() }

func TestTheMockAnswersWhatItWasToldAndChangesWhenTold(t *testing.T) {
	cm := mock.New(settings.Defaults())
	got, err := cm.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, settings.Defaults(), got)

	changed := settings.Defaults()
	changed.Replication = 5
	cm.Set(changed)
	got, err = cm.Settings(t.Context())
	require.NoError(t, err)
	require.Equal(t, 5, got.Replication)

	cm.Fail(errors.New("gone"))
	_, err = cm.Settings(t.Context())
	require.ErrorContains(t, err, "gone")
	cm.Fail(nil)
	_, err = cm.Settings(t.Context())
	require.NoError(t, err)
}

func TestTheMockListensOnCmsProtocolUntilClosed(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	n := node{Node: p, Served: service.NewServed(p.Host(), nil, rpc.Retry{For: 50 * time.Millisecond})}
	cm := mock.New(settings.Defaults()).On(n)
	require.Equal(t, mock.Descriptor, cm.Descriptor())
	require.NoError(t, cm.Close(), "closing one never started")
	require.NoError(t, cm.Start(t.Context()))
	require.Contains(t, p.Host().Mux().Protocols(), settings.Protocol)
	served, ok := n.Local(settings.Protocol)
	require.True(t, ok, "the node it started on does not serve cm's protocol with it")
	require.Same(t, cm, served)
	require.NoError(t, cm.Close())
}

// read is the region's settings as a reader on mn finds them through the settings
// client, with node the one serving them.
func read(t *testing.T, mn *peer.Mocknet, node *servicetest.Instance) settings.Region {
	t.Helper()
	reader := servicetest.New(t, mn, node)
	c := settings.On(servicetest.As(reader, "reader"))
	t.Cleanup(func() { c.Close() })
	var got settings.Region
	require.Eventually(t, func() bool {
		var err error
		got, err = c.Settings(t.Context())
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "the settings were never read")
	return got
}

// A mock answering the defaults is read as a cm is: a test reading through it reads
// what a fresh cm would answer.
func TestTheMockAnswersAsCmDoes(t *testing.T) {
	mn := peertest.Net(t)
	real := servicetest.New(t, mn)
	c, err := cm.New(real.For(t, cm.Name))
	require.NoError(t, err)
	real.Start(t, cm.Name, c)

	apart := peertest.Net(t)
	mocked := servicetest.New(t, apart)
	mocked.Start(t, service.CM, mock.New(settings.Defaults()).On(mocked.For(t, service.CM)))

	require.Equal(t, read(t, mn, real), read(t, apart, mocked))
}
