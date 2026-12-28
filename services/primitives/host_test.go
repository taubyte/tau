package primitives

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

func TestPrimitivesRunsFromWhatItsInstanceGivesIt(t *testing.T) {
	ctx := t.Context()
	n := newNetwork(t)
	n.working(t, &listing{}, &fires{status: 200})
	in := n.instance(t)

	p, err := New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	unstarted, err := New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	require.ErrorIs(t, unstarted.WaitForLeader(ctx), ErrForming, "a service never started has no group")
	require.Equal(t, Descriptor, p.Descriptor())
	in.Start(t, Descriptor.Name, p)
	found(t, in, n)
	require.NoError(t, p.WaitForLeader(ctx))

	// ITS GROUP IS ITS INSTANCE'S, and its queue is the one manifests declares.
	tier := guestOf(t, p.Local())
	require.NoError(t, tier.Send(ctx, grantFor(jobsID), "a", []byte("job")))
	depth, err := tier.Depth(ctx, grantFor(jobsID))
	require.NoError(t, err)
	require.Equal(t, uint64(1), depth.Ready)

	// ITS RECORDS ARE IN A DATABASE OF ITS OWN on the peer.
	_, err = tier.Append(ctx, grantFor(auditID), "line", []byte("line"))
	require.NoError(t, err)
	read, err := tier.Read(ctx, grantFor(auditID), "", 10)
	require.NoError(t, err)
	require.Len(t, read, 1)

	// A WINDOW WITH NO OTHER PRIMITIVES NODE TO GO TO goes to this one, which fires
	// through the workers discovery finds.
	s := p.(*server)
	_, clocked := s.workers()
	require.True(t, clocked)
	require.NoError(t, s.task(ctx, time.Now().Add(-time.Minute), time.Now()))
}

func TestPrimitivesRefusesWhatItCannotStartWith(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	in.Configure(Descriptor.Name, func(any) error { return errors.New("no such key") })
	_, err := New(in.For(t, Descriptor.Name))
	require.ErrorContains(t, err, "no such key")

	// A DEAD LETTER BOUND THE OPERATOR SET is the one kept.
	in.Configure(Descriptor.Name, func(into any) error {
		*into.(*Config) = Config{Sweep: time.Hour, DeadLetter: DeadLetterConfig{Age: time.Hour, Size: 10}}
		return nil
	})
	p, err := New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	in.Start(t, Descriptor.Name, p)
	s := p.(*server)
	require.Equal(t, retention{age: time.Hour, size: 10}, s.dead)
	require.Equal(t, time.Hour, s.sweep)
	_, clocked := s.workers()
	require.False(t, clocked, "no worker is on the network")
}

func TestTheClockIsDialledAsItsTasking(t *testing.T) {
	mn := peertest.Net(t)
	a, b := servicetest.New(t, mn), servicetest.New(t, mn)
	c, err := clocksOn{primitivesclient.New(a)}.Dial(b.ID())
	require.NoError(t, err)
	c.(*primitivesclient.Remote).Close()
}
