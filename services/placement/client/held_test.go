package client_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	heldv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/placement/held/v1/heldv1connect"
	placements "github.com/taubyte/tau/services/placement/client"
)

// holding is a node's service holding what it was given, keeping "kept" whatever
// the count, failing to let "broken" go and releasing anything else.
type holding struct{ resources []string }

func (h *holding) Report() placements.Report {
	var out placements.Report
	for _, r := range h.resources {
		out.Placements = append(out.Placements, placements.Placement{Resource: r, Port: 8080, Protocol: "http"})
	}
	return out
}

func (h *holding) Release(_ context.Context, resource string) error {
	switch resource {
	case "kept":
		return fmt.Errorf("%w: %s", placements.ErrKept, resource)
	case "broken":
		return errors.New("the instance would not stop")
	}
	h.resources = slices.DeleteFunc(h.resources, func(r string) bool { return r == resource })
	return nil
}

// reporting is a node's service that reports and releases nothing.
type reporting struct{}

func (reporting) Report() placements.Report { return placements.Report{} }

// unreleased is a release a node refuses with code.
type unreleased struct {
	service, resource string
	code              connect.Code
}

// A node's service answers placement's collector with what it holds, and lets a
// resource go when asked, answering with what it holds after. One it keeps, one it
// cannot let go, a service that releases nothing and one the node does not run are
// each told apart.
func TestANodesServiceReleasesWhatTheCollectorAsks(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	worker, err := placements.Hold(ctx, at, "worker", &holding{resources: []string{"kept", "surplus"}})
	require.NoError(t, err)
	t.Cleanup(func() { worker.Close() })
	gateway, err := placements.Hold(ctx, at, "gateway", reporting{})
	require.NoError(t, err)
	t.Cleanup(func() { gateway.Close() })

	gc := servicetest.New(t, mn, at)
	conn, err := rpc.NewClient(gc.Host(), at.ID(), placements.HeldProtocol)
	require.NoError(t, err)
	t.Cleanup(conn.Close)
	h := heldv1connect.NewHeldServiceClient(conn.HTTP(), conn.URL(), codec.Option())

	placed := func(service string) (*connect.Response[heldv1.PlacementsResponse], error) {
		return rpctest.Again(t, func() (*connect.Response[heldv1.PlacementsResponse], error) {
			return h.Placements(ctx, connect.NewRequest(&heldv1.PlacementsRequest{Service: service}))
		})
	}
	held, err := placed("worker")
	require.NoError(t, err)
	require.Len(t, held.Msg.GetPlacements(), 2)
	require.Equal(t, uint32(8080), held.Msg.GetPlacements()[0].GetPort())
	require.Equal(t, "http", held.Msg.GetPlacements()[0].GetProtocol())
	_, err = placed("proxy")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	res, err := rpctest.Again(t, func() (*connect.Response[heldv1.ReleaseResponse], error) {
		return h.Release(ctx, connect.NewRequest(&heldv1.ReleaseRequest{Service: "worker", Resource: "surplus"}))
	})
	require.NoError(t, err)
	require.Len(t, res.Msg.GetPlacements(), 1, "the answer is not what the node holds after")
	require.Equal(t, "kept", res.Msg.GetPlacements()[0].GetResource())

	// A release the node refuses as Unavailable answers as one the network broke, so
	// each refusal is read of a call the network carried whole.
	for _, tc := range []unreleased{
		{"worker", "", connect.CodeInvalidArgument},
		{"proxy", "r", connect.CodeNotFound},
		{"gateway", "r", connect.CodeUnimplemented},
		{"worker", "kept", connect.CodeFailedPrecondition},
		{"worker", "broken", connect.CodeUnavailable},
	} {
		for {
			faulted := mn.Faulted(gc.ID(), at.ID())
			_, err := h.Release(ctx, connect.NewRequest(&heldv1.ReleaseRequest{Service: tc.service, Resource: tc.resource}))
			if mn.Faulted(gc.ID(), at.ID()) == faulted {
				require.Equal(t, tc.code, connect.CodeOf(err), "%s releasing %q: %v", tc.service, tc.resource, err)
				break
			}
			require.True(t, rpctest.SendAgain(err) || connect.CodeOf(err) == tc.code, "%s releasing %q: %v", tc.service, tc.resource, err)
		}
	}
}
