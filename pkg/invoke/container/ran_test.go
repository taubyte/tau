package container

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/containers/core"
	"github.com/taubyte/tau/pkg/invoke"
)

// A container that was handed a request and failed ran it; one that refused it
// before running any of it says it is not servable, so another node may take it.

func TestARunThatFailedRanAndOneNeverCreatedDidNot(t *testing.T) {
	rt := newFakeBackend()
	rt.imagePresent = true
	rt.run = func(*core.ContainerConfig, []byte) (string, string, int) { return "", "boom\n", 3 }
	pool, err := invoke.NewPool(invoke.WithRuntime(newRuntime(t, rt, Image{Ref: "acme/exporter:2"}, nil)))
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })

	_, err = pool.Do(t.Context(), jobSpec(), &invoke.Request{})
	require.ErrorIs(t, err, ErrJobFailed)
	require.ErrorIs(t, err, invoke.ErrRan)

	rt.mu.Lock()
	rt.createErr = errors.New("the daemon is not answering")
	rt.mu.Unlock()
	_, err = pool.Do(t.Context(), jobSpec(), &invoke.Request{})
	require.ErrorIs(t, err, invoke.ErrNotServable)
	require.NotErrorIs(t, err, invoke.ErrRan)
}

func TestAClosedContainerOrOneThatCannotBeReachedRefusesARequest(t *testing.T) {
	rt := newFakeBackend()
	rt.imagePresent = true
	e := newRuntime(t, rt, Image{Ref: "acme/shop:1"}, nil)

	inst, err := e.Start(context.Background(), spec())
	require.NoError(t, err)
	rt.closeAll()
	_, err = inst.Serve(t.Context(), &invoke.Request{Path: "/"})
	require.ErrorIs(t, err, invoke.ErrNotServable, "nothing listened, so nothing was sent")

	require.NoError(t, inst.Close())
	_, err = inst.Serve(t.Context(), &invoke.Request{Path: "/"})
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, err, invoke.ErrNotServable)
}
