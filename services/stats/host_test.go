package stats

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/stats"
)

// instance is a node's instance as stats sees it: its peer, what runs on it, its
// cloud and its section.
type instance struct {
	peer.Node
	*service.Served
	running []service.Running
	config  func(any) error
}

func (i *instance) Peer() peer.Node            { return i.Node }
func (i *instance) Running() []service.Running { return i.running }
func (i *instance) Root() string               { return "" }
func (i *instance) Cloud() string              { return "test" }
func (*instance) Region() string               { return "" }
func (*instance) Now() time.Time               { return time.Now() }
func (i *instance) Config(into any) error {
	if i.config != nil {
		return i.config(into)
	}
	return nil
}

// sockets is a service that adds its part to the report.
type sockets struct{}

func (sockets) Report(s *Snapshot) {
	s.Sockets = append(s.Sockets, stats.Socket{Host: "db.example", Port: 5432})
	s.Serving = append(s.Serving, "db.example", "worker")
}

func TestStatsReportsWhatItsInstanceRuns(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	d := New()

	// BEFORE IT STARTS IT KNOWS NOBODY, and says so rather than failing.
	require.Nil(t, d.Routes("worker"))
	require.Nil(t, d.Fresh())
	require.Nil(t, d.All())
	require.Zero(t, d.Pending(time.Minute))
	_, ok := d.Get(p.ID().String())
	require.False(t, ok)

	h := &instance{Node: p, running: []service.Running{
		{Name: "worker", Service: sockets{}},
		{Name: Descriptor.Name, Service: d},
		{Service: "not a service"},
	}}
	require.NoError(t, d.Start(t.Context(), h))
	t.Cleanup(func() { d.Close() })

	var row stats.Node
	require.Eventually(t, func() bool {
		row, ok = d.Get(p.ID().String())
		return ok
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, []string{"db.example", Descriptor.Name, "worker"}, row.Serving, "sorted, once each")
	require.Equal(t, []stats.Socket{{Host: "db.example", Port: 5432}}, row.Sockets)
	require.Equal(t, p.ID().String(), d.Peer())
}

func TestStatsRefusesWhatItCannotStartWith(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	h := &instance{Node: p, config: func(any) error { return errors.New("no such key") }}
	require.ErrorContains(t, New().Start(t.Context(), h), "no such key")

	h.config = func(into any) error {
		into.(*Config).Interval = -time.Second
		return nil
	}
	require.Error(t, New().Start(t.Context(), h))
}
