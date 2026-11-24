package cm

import (
	"fmt"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

func (f *fleet) allocator(t *testing.T) *Allocator {
	t.Helper()
	a, err := NewAllocator(f.host(t), fleetAt{f})
	require.NoError(t, err)
	t.Cleanup(func() { a.Close() })
	f.connect(t)
	return a
}

// asked writes project's ask for fqdn at when, as a cm node that took it did.
func (f *fleet) asked(t *testing.T, fqdn, project string, when int64) {
	t.Helper()
	require.NoError(t, f.db.Put(t.Context(), fmt.Sprintf("%s%s/%s/%020d", generatedPrefix, fqdn, project, when), []byte(fqdn)))
}

func TestAGeneratedNameIsTheFirstProjectsToAskForIt(t *testing.T) {
	f := newFleet(t, 2, false)
	a := f.allocator(t)
	api, apex := schema.GeneratedHost("api", projectID), schema.GeneratedHost("", projectID)

	got, err := a.Allocate(t.Context(), projectID, []string{api, apex})
	require.NoError(t, err)
	require.Equal(t, []string{api + "." + zone, apex + "." + zone}, got)

	again, err := a.Allocate(t.Context(), projectID, []string{"API." + apex + "."})
	require.NoError(t, err)
	require.Equal(t, got[:1], again, "the same name on every ask, however it is spelled")
	keys, err := f.db.List(t.Context(), generatedPrefix+got[0]+"/")
	require.NoError(t, err)
	require.Len(t, keys, 1, "a project asking again writes nothing")

	none, err := a.Allocate(t.Context(), projectID, nil)
	require.NoError(t, err)
	require.Empty(t, none)

	_, err = a.Allocate(t.Context(), otherID, []string{api})
	require.ErrorIs(t, err, ErrNotGenerated, "a name under another project's label is not this one's to ask for")
	_, err = a.Allocate(t.Context(), "not a project", []string{api})
	require.ErrorIs(t, err, ErrNotGenerated)
}

// Two projects whose ids derive one label ask for one name: the one that asked
// first holds it, the id breaking a tie, on every node.
func TestAGeneratedNameAskedForTwiceIsHeldByWhoAskedFirst(t *testing.T) {
	f := newFleet(t, 2, false)
	a := f.allocator(t)

	shop := schema.GeneratedHost("shop", projectID)
	f.asked(t, shop+"."+zone, otherID, 1)
	_, err := a.Allocate(t.Context(), projectID, []string{shop})
	require.ErrorIs(t, err, ErrTaken)
	require.ErrorContains(t, err, shop+"."+zone)
	_, err = a.Allocate(t.Context(), projectID, []string{shop})
	require.ErrorIs(t, err, ErrTaken, "asking again changes nothing")

	tie := schema.GeneratedHost("tie", projectID)
	f.asked(t, tie+"."+zone, otherID, 1)
	f.asked(t, tie+"."+zone, projectID, 1)
	_, err = a.Allocate(t.Context(), projectID, []string{tie})
	require.NoError(t, err, "a tie is the lower id's")

	late := schema.GeneratedHost("late", projectID)
	f.asked(t, late+"."+zone, projectID, 1)
	f.asked(t, late+"."+zone, otherID, 2)
	for _, n := range f.nodes {
		holder, asked, err := n.holder(t.Context(), late+"."+zone, projectID)
		require.NoError(t, err)
		require.True(t, asked)
		require.Equal(t, projectID, holder, "every node reads one holder")
	}
}

// A name that is not DNS labels is refused before anything is written, and a key
// under a name's prefix that is not one project's ask decides nothing.
func TestANameThatIsNotLabelsHoldsNothing(t *testing.T) {
	f := newFleet(t, 1, false)
	a := f.allocator(t)
	api := schema.GeneratedHost("api", projectID)
	planted := api + "." + zone + "/x/00000000000000000000." + schema.GeneratedHost("", otherID)

	for _, name := range []string{planted, "." + api, "a_b." + api} {
		_, err := a.Allocate(t.Context(), otherID, []string{name})
		require.ErrorIs(t, err, ErrNotGenerated, name)
	}
	keys, err := f.db.List(t.Context(), generatedPrefix)
	require.NoError(t, err)
	require.Empty(t, keys)

	for _, rest := range []string{"x/00000000000000000000", otherID + "/1", otherID + "/0000000000000000000x", otherID, "01A1E69D-9222-7CB7-AEC1-EADFFFD7AC13/00000000000000000000"} {
		require.NoError(t, f.db.Put(t.Context(), generatedPrefix+api+"."+zone+"/"+rest, nil))
	}
	got, err := a.Allocate(t.Context(), projectID, []string{api})
	require.NoError(t, err)
	require.Equal(t, []string{api + "." + zone}, got)
}

func TestAnAllocatorWithNoCmAllocatesNothing(t *testing.T) {
	_, err := NewAllocator(nil, at{})
	require.ErrorIs(t, err, ErrNoHost)

	h := peertest.Net(t).Mock(t.Context())
	t.Cleanup(h.Close)
	a, err := NewAllocator(h.Host(), at{})
	require.NoError(t, err)
	t.Cleanup(func() { a.Close() })
	_, err = a.Allocate(t.Context(), projectID, []string{"api"})
	require.ErrorIs(t, err, ErrNoPeers)

	gone, err := NewAllocator(h.Host(), at{peers: []peer.ID{peertest.Net(t).Mock(t.Context()).ID()}})
	require.NoError(t, err)
	t.Cleanup(func() { gone.Close() })
	_, err = gone.Allocate(t.Context(), projectID, []string{"api"})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrTaken)
}
