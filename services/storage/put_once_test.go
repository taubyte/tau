package storage

import (
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"
)

// A PUT ASKED AGAIN UNDER ITS ID IS ONE VERSION: the node that took it answers the
// version it became. A put with no id is a version each time.
func TestAPutAskedAgainUnderItsIdIsOneVersion(t *testing.T) {
	ctx := t.Context()
	at := assetsOf(t, "site-code")
	c := newCluster(t, 3, fixedCatalog{at})
	writer := c.client(t, 0, 0)

	first, err := writer.Put(ctx, at, "build-1", Object{ID: "put-1"}, strings.NewReader("once"))
	require.NoError(t, err)
	again, err := writer.Put(ctx, at, "build-1", Object{ID: "put-1"}, strings.NewReader("once"))
	require.NoError(t, err)
	require.Equal(t, first.Stamp, again.Stamp)
	versions, err := writer.Versions(ctx, at, "build-1", 0)
	require.NoError(t, err)
	require.Len(t, versions, 1)

	_, err = writer.Put(ctx, at, "build-1", Object{}, strings.NewReader("once"))
	require.NoError(t, err)
	versions, err = writer.Versions(ctx, at, "build-1", 0)
	require.NoError(t, err)
	require.Len(t, versions, 2, "a put with no id was taken for one before it")
}

// A PUT NOT YET SAFE IS FINISHED AT ITS STAMP when asked again under its id: the
// holds and rows it wrote are keyed by that stamp, so the repeat adds no second
// version and keeps the bytes for no second one.
func TestAPutNotYetSafeIsFinishedAtItsStampWhenAskedAgain(t *testing.T) {
	ctx := t.Context()
	at := assetsOf(t, "site-code")
	c := newCluster(t, 3, fixedCatalog{at})
	writer := c.client(t, 0, 0)

	for _, id := range c.ids[1:] {
		c.swarm.down[id] = true
	}
	_, err := writer.Put(ctx, at, "build-1", Object{ID: "put-1"}, strings.NewReader("late"))
	require.ErrorIs(t, err, ErrUnderHeld)
	for _, id := range c.ids[1:] {
		c.swarm.down[id] = false
	}

	v, err := writer.Put(ctx, at, "build-1", Object{ID: "put-1"}, strings.NewReader("late"))
	require.NoError(t, err)
	root, err := cid.Decode(v.Record.RootCID)
	require.NoError(t, err)
	refs, err := c.nodes[0].local.ReferencesTo(ctx, root)
	require.NoError(t, err)
	require.Len(t, refs, 1, "the repeat kept the bytes for a second version")
	require.Equal(t, v.Stamp, refs[0].Stamp)

	// The same id with other bytes, before the first is done, is a put of those.
	for _, id := range c.ids[1:] {
		c.swarm.down[id] = true
	}
	_, err = writer.Put(ctx, at, "build-2", Object{ID: "put-2"}, strings.NewReader("first"))
	require.ErrorIs(t, err, ErrUnderHeld)
	for _, id := range c.ids[1:] {
		c.swarm.down[id] = false
	}
	other, err := writer.Put(ctx, at, "build-2", Object{ID: "put-2"}, strings.NewReader("second"))
	require.NoError(t, err)
	current, err := writer.Current(ctx, at, "build-2")
	require.NoError(t, err)
	require.Equal(t, other.Record.RootCID, current.Record.RootCID)
}
