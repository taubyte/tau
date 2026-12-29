package client_test

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	"github.com/taubyte/tau/services/cm/client"
)

// answering is a cm node keeping every upload and assigning every deployment, counting
// what it was asked across every node it serves on.
type answering struct {
	cmv1connect.UnimplementedCertificateServiceHandler
	cmv1connect.UnimplementedGeneratedDomainServiceHandler
	uploads, assigns atomic.Int32
}

func (a *answering) Upload(context.Context, *connect.Request[cmv1.UploadRequest]) (*connect.Response[cmv1.Issued], error) {
	a.uploads.Add(1)
	return connect.NewResponse(&cmv1.Issued{}), nil
}

func (a *answering) Assign(context.Context, *connect.Request[cmv1.DeploymentRef]) (*connect.Response[cmv1.GeneratedDomain], error) {
	a.assigns.Add(1)
	return connect.NewResponse(&cmv1.GeneratedDomain{Label: "made"}), nil
}

// twoAnswering is two cm nodes answering as cm does, and a client on a node that
// finds both and loses answers when the Losing says.
func twoAnswering(t *testing.T) (*answering, *client.Client, *rpctest.Losing) {
	t.Helper()
	mn := peertest.Net(t)
	cm := &answering{}
	mux := http.NewServeMux()
	mux.Handle(cmv1connect.NewCertificateServiceHandler(cm))
	mux.Handle(cmv1connect.NewGeneratedDomainServiceHandler(cm))
	first := servicetest.New(t, mn)
	second := servicetest.New(t, mn)
	for _, at := range []*servicetest.Instance{first, second} {
		l, err := rpc.Listen(t.Context(), at.Host(), client.Protocol, mux)
		require.NoError(t, err)
		t.Cleanup(func() { l.Close() })
	}
	n := servicetest.New(t, mn, first, second)
	servicetest.Finds(t, n, client.Protocol, first.ID(), second.ID())
	lossy, l := rpctest.LoseOn(n.Node, client.Protocol)
	return cm, client.New(lossy), l
}

// AN UPLOAD WHOSE ANSWER WAS LOST IS ASKED OF NO OTHER NODE, being a write carrying no
// id: each upload keeps the certificate once more.
func TestAnUploadWhoseAnswerWasLostIsAskedOfNoOtherNode(t *testing.T) {
	for name, lose := range map[string]func(*rpctest.Losing){"before its headers": (*rpctest.Losing).NextBeforeHeaders, "in its body": (*rpctest.Losing).Next} {
		t.Run(name, func(t *testing.T) {
			cm, c, l := twoAnswering(t)
			kept := c.Kept()
			t.Cleanup(func() { kept.Close() })

			lose(l)
			_, err := kept.Upload(t.Context(), &cmv1.CertificateRef{Project: project, Id: certificateID}, []byte("chain"), []byte("key"), []string{"www." + customZone})
			require.True(t, rpc.Lost(err), "%v", err)
			require.EqualValues(t, 1, cm.uploads.Load(), "an upload whose answer was lost was asked of another node")
			require.Equal(t, 1, l.Lost())
		})
	}
}

// AN ASSIGNMENT WHOSE ANSWER WAS LOST IS ASKED OF THE NEXT NODE: it is made on the
// first ask, and answered on each after.
func TestAnAssignmentWhoseAnswerWasLostIsAskedOfTheNextNode(t *testing.T) {
	cm, c, l := twoAnswering(t)
	generated := c.Generated()
	t.Cleanup(func() { generated.Close() })

	l.NextBeforeHeaders()
	got, err := generated.Assign(t.Context(), &cmv1.DeploymentRef{Project: project, Environment: "prod"})
	require.NoError(t, err, "an assignment whose answer was lost was not asked again")
	require.Equal(t, "made", got.GetLabel())
	require.EqualValues(t, 2, cm.assigns.Load())
	require.Equal(t, 1, l.Lost())
}
