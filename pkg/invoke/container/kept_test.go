package container

import (
	"context"
	"errors"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/containers/core"
	"github.com/taubyte/tau/pkg/invoke"
)

// keptOn is a node running rt whose assets keep one image, bafyshop.
func keptOn(rt *fakeBackend) node {
	n := on(rt)
	n.Assets = archives{"bafyshop": "the archive"}
	return n
}

const keptShop = "registry.tau.invalid/bafyshop:latest"

// AN IMAGE A BUILD MADE IS LOADED, NOT PULLED: read from where the node keeps it,
// loaded under a name made of its artifact, and run by that name, once.
func TestAKeptImageIsLoadedFromTheNodesAssetsAndRunByItsName(t *testing.T) {
	rt := newFakeBackend()
	e := newRuntimeOn(t, keptOn(rt), Image{Ref: "bafyshop", Kept: true}, nil)

	for range 2 {
		inst, err := e.Start(t.Context(), spec())
		require.NoError(t, err)
		defer inst.Close()
	}

	created, _, _ := rt.snapshot()
	require.Len(t, created, 2)
	for _, cfg := range created {
		require.Equal(t, keptShop, cfg.Image)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	require.Equal(t, []string{keptShop + " the archive"}, rt.loaded, "loaded once, then present")
	require.Zero(t, rt.pulls, "nothing can pull an image a build made")
}

// A KEPT IMAGE'S NAME IS MADE OF ITS ARTIFACT, in a scope only kept images are in;
// any other image is its reference.
func TestAKeptImageIsNamedInAScopeOfItsOwn(t *testing.T) {
	require.Equal(t, keptShop, Named(Image{Ref: "bafyshop", Kept: true}))
	require.Equal(t, "nginx:1.27", Named(Image{Ref: "nginx:1.27"}))

	in, err := path.Match(KeptImages, Named(Image{Ref: "bafyshop", Kept: true}))
	require.NoError(t, err)
	require.True(t, in)
	in, err = path.Match(KeptImages, Named(Image{Ref: "nginx:1.27"}))
	require.NoError(t, err)
	require.False(t, in)
}

// INSTANCES STARTING TOGETHER LOAD IT ONCE.
func TestInstancesStartingTogetherLoadAKeptImageOnce(t *testing.T) {
	rt := newFakeBackend()
	rt.loading = make(chan struct{})
	e := newRuntimeOn(t, keptOn(rt), Image{Ref: "bafyshop", Kept: true}, nil)

	const starts = 3
	var wg sync.WaitGroup
	errs := make(chan error, starts)
	insts := make(chan invoke.Instance, starts)
	for range starts {
		wg.Go(func() {
			inst, err := e.Start(t.Context(), spec())
			errs <- err
			if err == nil {
				insts <- inst
			}
		})
	}
	require.Eventually(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.asked >= starts
	}, 5*time.Second, time.Millisecond, "every start found the image missing before any load ended")
	close(rt.loading)
	wg.Wait()
	close(errs)
	close(insts)
	for inst := range insts {
		defer inst.Close()
	}
	for err := range errs {
		require.NoError(t, err)
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	require.Equal(t, []string{keptShop + " the archive"}, rt.loaded)
}

// A START THAT GIVES UP stops waiting for the load it began, and the load goes on
// for the starts that share it: it runs under none of their contexts.
func TestALoadSharedByStartsOutlivesTheStartThatBeganIt(t *testing.T) {
	rt := newFakeBackend()
	rt.loading = make(chan struct{})
	e := newRuntimeOn(t, keptOn(rt), Image{Ref: "bafyshop", Kept: true}, nil)

	first, giveUp := context.WithCancel(t.Context())
	defer giveUp()
	firstErr := make(chan error, 1)
	go func() {
		inst, err := e.Start(first, spec())
		if err == nil {
			inst.Close()
		}
		firstErr <- err
	}()
	require.Eventually(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.begun == 1
	}, 5*time.Second, time.Millisecond, "the first start began the load")

	type started struct {
		inst invoke.Instance
		err  error
	}
	second := make(chan started, 1)
	go func() {
		inst, err := e.Start(t.Context(), spec())
		second <- started{inst, err}
	}()
	require.Eventually(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.asked >= 3
	}, 5*time.Second, time.Millisecond, "the second start found the image missing")

	giveUp()
	select {
	case err := <-firstErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the start that gave up still waits for the load")
	}

	close(rt.loading)
	got := <-second
	require.NoError(t, got.err)
	defer got.inst.Close()

	rt.mu.Lock()
	defer rt.mu.Unlock()
	require.Equal(t, []string{keptShop + " the archive"}, rt.loaded)
	require.Equal(t, 1, rt.begun, "the second start shared the first's load")
}

// WHAT CANNOT BE READ OR LOADED reaches the caller, and starts nothing.
func TestAKeptImageThatCannotBeReadOrLoadedStartsNothing(t *testing.T) {
	rt := newFakeBackend()
	e := newRuntimeOn(t, keptOn(rt), Image{Ref: "bafygone", Kept: true}, nil)
	_, err := e.Start(t.Context(), spec())
	require.ErrorContains(t, err, "reading image bafygone: bafygone is not kept")

	rt.loadErr = errors.New("no space left on device")
	e = newRuntimeOn(t, keptOn(rt), Image{Ref: "bafyshop", Kept: true}, nil)
	_, err = e.Start(t.Context(), spec())
	require.ErrorContains(t, err, "loading image bafyshop: no space left on device")

	_, err = e.Start(t.Context(), jobSpec())
	require.ErrorContains(t, err, "loading image bafyshop", "a run to completion loads its image as it starts too")

	created, _, _ := rt.snapshot()
	require.Empty(t, created)
}

// A RUN TO COMPLETION FROM A KEPT IMAGE loads it when it starts, and each run
// creates its container from the name it was loaded as.
func TestARunToCompletionLoadsItsKeptImageWhenItStarts(t *testing.T) {
	rt := newFakeBackend()
	rt.run = func(*core.ContainerConfig, []byte) (string, string, int) { return "done", "", 0 }
	e := newRuntimeOn(t, keptOn(rt), Image{Ref: "bafyshop", Kept: true}, nil)

	inst, err := e.Start(t.Context(), jobSpec())
	require.NoError(t, err)
	defer inst.Close()
	rt.mu.Lock()
	require.Equal(t, []string{keptShop + " the archive"}, rt.loaded)
	rt.mu.Unlock()

	got, err := inst.Serve(t.Context(), &invoke.Request{})
	require.NoError(t, err)
	require.Equal(t, "done", string(got.Body))
	created, _, _ := rt.snapshot()
	require.Len(t, created, 1)
	require.Equal(t, keptShop, created[0].Image)
}
