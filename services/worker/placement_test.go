package worker

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// oneObject is manifests that resolve every deployment to one object.
type oneObject struct{}

func (oneObject) Resolve(context.Context, string, string) (manifests.Pointer, error) {
	return manifests.Pointer{Object: "object"}, nil
}

func (oneObject) Object(context.Context, manifests.ObjectID) ([]byte, error) {
	return []byte("compiled"), nil
}

// asked is placement answering a worker's ask as told, keeping what it was asked.
type asked struct {
	mu      sync.Mutex
	allowed bool
	err     error
	of      []string
}

func (a *asked) Provision(_ context.Context, service, resource string) (bool, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.of = append(a.of, service+" "+resource)
	return a.allowed, "no room", a.err
}

// A project the worker does not hold is loaded only once placement allows it; a
// refusal fails the load, and a placement that cannot be asked holds nothing up.
func TestAProjectIsLoadedOnPlacementsPermission(t *testing.T) {
	ctx := t.Context()
	p := &asked{allowed: true}
	src := newProvisioning(oneObject{}, p)
	_, err := src.Object(ctx, "object")
	require.NoError(t, err, "an object never resolved was asked about")
	require.Empty(t, p.of)

	_, err = src.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	compiled, err := src.Object(ctx, "object")
	require.NoError(t, err)
	require.Equal(t, []byte("compiled"), compiled)
	require.Equal(t, []string{"worker shop/prod"}, p.of)

	p.allowed = false
	_, err = src.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	_, err = src.Object(ctx, "object")
	require.ErrorIs(t, err, ErrRefused)
	require.ErrorContains(t, err, "no room")

	p.err = errors.New("placement is out")
	_, err = src.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	_, err = src.Object(ctx, "object")
	require.NoError(t, err, "a placement that could not be asked held the load up")
}

// The worker tells placement its room and the deployments it holds, none until a
// request loads one.
func TestTheWorkerReportsWhatItHolds(t *testing.T) {
	n, _, _ := makeNode(t, peertest.Net(t), Config{Services: []string{Manifests, Worker}}, prebuilt())
	got := reporting{n.worker, n.running}.Report()
	require.Equal(t, 1.0, got.Room)
	require.Zero(t, got.Handling)
	require.Empty(t, got.Placements)
}
