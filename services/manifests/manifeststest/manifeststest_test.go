package manifeststest

import (
	"errors"
	"fmt"
	"runtime"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/services/manifests/client"
)

// shop is shop's prod at revision, holding compiled.
func shop(revision uint64, compiled string) client.Publication {
	return client.Publication{
		Project: "shop", Environment: "prod", Revision: revision, Compiled: []byte(compiled),
		Builds: map[string]string{"res": compiled},
	}
}

// failing is a test that records what it fails with, and stops there as a test does.
type failing struct {
	testing.TB
	failed string
}

func (f *failing) Fatalf(format string, args ...any) {
	f.failed = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// steps is one call's answers, in turn.
type steps struct {
	answers []error
	sent    int
}

func (s *steps) do() error {
	err := s.answers[s.sent]
	s.sent++
	return err
}

// A publication is held by a manifests node that another node finds by discovery.
func TestAPublicationIsReadWhereverDiscoveryFindsManifests(t *testing.T) {
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	register := Serve(t, at)
	id := register.Publish(t, shop(1, "whole"))
	require.Equal(t, client.IDOf([]byte("whole")), id)

	reader := servicetest.New(t, mn, at)
	servicetest.Finds(t, reader, client.Protocol, at.ID())
	table := client.New(reader).Table()
	t.Cleanup(func() { table.Close() })

	p, err := rpctest.Again(t, func() (client.Pointer, error) { return table.Resolve(t.Context(), "shop", "prod") })
	require.NoError(t, err)
	require.Equal(t, id, p.Address())
	require.Equal(t, uint64(1), p.Revision)
	require.Equal(t, map[string]string{"res": "whole"}, p.Builds)
}

// A publication manifests refuses fails the test with what manifests answered.
func TestARefusedPublicationFailsTheTest(t *testing.T) {
	register := Serve(t, servicetest.New(t, peertest.Net(t)))
	f := &failing{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		register.Publish(f, client.Publication{Environment: "prod", Compiled: []byte("whole")})
		f.failed = "published"
	}()
	<-done
	require.Contains(t, f.failed, "manifeststest: publishing /prod: ")
	require.Contains(t, f.failed, client.ErrNoProject.Error())
}

// A call is sent again while manifests is still being found and while it answers to
// send again, and not after it answers.
func TestACallIsSentAgainWhileItsAnswerSaysTo(t *testing.T) {
	r := &Register{}
	s := &steps{answers: []error{
		service.ErrNoneRuns,
		connect.NewError(connect.CodeUnavailable, errors.New("electing")),
		nil,
	}}
	r.until(t, "sending", s.do)
	require.Equal(t, 3, s.sent)
}

func TestMemoryAnswersAsManifestsDoes(t *testing.T) {
	table := Memory(t)
	id, err := table.Publish(t.Context(), shop(1, "whole"))
	require.NoError(t, err)

	p, err := table.Resolve(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, id, p.Address())

	compiled, err := table.Object(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, "whole", string(compiled))

	_, err = table.Publish(t.Context(), client.Publication{Environment: "prod", Compiled: []byte("whole")})
	require.ErrorIs(t, err, client.ErrNoProject)
}
