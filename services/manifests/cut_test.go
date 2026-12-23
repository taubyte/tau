package manifests

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/taubyte/tau/services/manifests/client"

	"github.com/stretchr/testify/require"
)

func publishCut(t *testing.T, r *State, rev uint64, views map[string]string) client.Publication {
	t.Helper()
	p := client.Publication{Project: "shop", Environment: "prod", Revision: rev, Compiled: []byte("whole " + string(rune('0'+rev))), Views: []client.View{}}
	for d, body := range views {
		p.Views = append(p.Views, client.View{Destination: d, Compiled: []byte(body)})
	}
	_, err := r.Publish(ctx, p)
	require.NoError(t, err)
	return p
}

func TestADestinationReadsItsView(t *testing.T) {
	r, _ := newRegister(t)
	publishCut(t, r, 1, map[string]string{"region-1": "region-1 view", "region-2": "region-2 view"})

	r1, err := r.ResolveView(ctx, "shop", "prod", "region-1")
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("region-1 view")), r1.Object)
	require.EqualValues(t, 1, r1.Revision)
	body, err := r.Object(ctx, r1.Object)
	require.NoError(t, err)
	require.Equal(t, "region-1 view", string(body))

	m, id, err := r.Manifest(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, r1.Manifest, id)
	require.Equal(t, client.IDOf([]byte("whole 1")), m.Object, "the whole object travels with the views")
	require.False(t, m.Whole)
	require.Len(t, m.Views, 2)

	_, err = r.ResolveView(ctx, "shop", "prod", "region-3")
	require.ErrorIs(t, err, client.ErrNoView)
	_, err = r.ResolveView(ctx, "shop", "staging", "region-1")
	require.ErrorIs(t, err, client.ErrNotPublished)

	// the whole object is still what Resolve names, for whoever needs all of it
	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, m.Object, p.Object)
}

func TestADestinationLearnsItsAssignments(t *testing.T) {
	r, _ := newRegister(t)
	publishCut(t, r, 1, map[string]string{"region-1": "a", "region-2": "b"})
	_, err := r.Publish(ctx, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"),
		Views: []client.View{{Destination: "region-2", Compiled: []byte("blog region-2")}}})
	require.NoError(t, err)

	names := func(as []client.Assignment) []string {
		var out []string
		for _, a := range as {
			out = append(out, a.Project+"/"+a.Environment)
		}
		return out
	}
	r2, err := r.Assigned(ctx, "region-2")
	require.NoError(t, err)
	require.Equal(t, []string{"blog/prod", "shop/prod"}, names(r2))
	r1, err := r.Assigned(ctx, "region-1")
	require.NoError(t, err)
	require.Equal(t, []string{"shop/prod"}, names(r1))

	// Revision 2 is not in region-2 any more: its old row remains, and it is not listed.
	publishCut(t, r, 2, map[string]string{"region-1": "a2"})
	r2, err = r.Assigned(ctx, "region-2")
	require.NoError(t, err)
	require.Equal(t, []string{"blog/prod"}, names(r2))
	_, err = r.ResolveView(ctx, "shop", "prod", "region-2")
	require.ErrorIs(t, err, client.ErrNoView)
	r1, err = r.Assigned(ctx, "region-1")
	require.NoError(t, err)
	require.EqualValues(t, 2, r1[0].View.Revision)

	// AN EMPTY VIEW IS A VIEW: what it holds was removed, and the destination is told.
	publishCut(t, r, 3, map[string]string{"region-1": "{}", "region-2": "{}"})
	r2, err = r.Assigned(ctx, "region-2")
	require.NoError(t, err)
	require.Equal(t, []string{"blog/prod", "shop/prod"}, names(r2))

	none, err := r.Assigned(ctx, "region-3")
	require.NoError(t, err)
	require.Empty(t, none)
}

func TestAReaderToleratesWhatHasNotArrived(t *testing.T) {
	r, store := newRegister(t)
	publishCut(t, r, 1, map[string]string{"region-1": "region-1 1"})
	publishCut(t, r, 2, map[string]string{"region-1": "region-1 2"})

	// the view of revision 2 has not replicated here yet
	held := store.m
	delete(held, objectKey(client.IDOf([]byte("region-1 2"))))
	v, err := r.ResolveView(ctx, "shop", "prod", "region-1")
	require.NoError(t, err)
	require.EqualValues(t, 1, v.Revision)

	// a revision-3 row whose manifest has not arrived is not a revision yet
	held[manifestKey("shop", "prod", 3, "f00")] = nil
	v, err = r.ResolveView(ctx, "shop", "prod", "region-1")
	require.NoError(t, err)
	require.EqualValues(t, 1, v.Revision)

	// nothing whole at all is not published, rather than an error
	delete(held, objectKey(client.IDOf([]byte("region-1 1"))))
	_, err = r.ResolveView(ctx, "shop", "prod", "region-1")
	require.ErrorIs(t, err, client.ErrNotPublished)
}

func TestConcurrentRevisionsResolveTheSameEverywhere(t *testing.T) {
	a, store := newRegister(t)
	b, err := NewState(WithStore(store))
	require.NoError(t, err)

	_, err = a.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("x"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("from a")}}})
	require.NoError(t, err)
	// b's process holds no lock a's did, and a replicated store orders nothing: model a
	// second node publishing the same revision by writing beside a's entry, as it would.
	require.NoError(t, b.publishViews(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1,
		Views: []client.View{{Destination: "region-1", Compiled: []byte("from b")}}}, client.IDOf([]byte("y"))))

	entries, err := a.entriesUnder(ctx, manifestPrefix+"shop/prod/")
	require.NoError(t, err)
	require.Len(t, entries, 2, "one key per entry: neither overwrote the other")
	va, err := a.ResolveView(ctx, "shop", "prod", "region-1")
	require.NoError(t, err)
	vb, err := b.ResolveView(ctx, "shop", "prod", "region-1")
	require.NoError(t, err)
	require.Equal(t, va, vb)
	require.Equal(t, entries[0].id, va.Manifest, "the lowest manifest id wins a tie")
}

func TestAnUncutPublicationIsWholeEverywhere(t *testing.T) {
	r, _ := newRegister(t)
	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("all")})
	require.NoError(t, err)
	for _, d := range []string{"default", "region-1"} {
		v, err := r.ResolveView(ctx, "shop", "prod", d)
		require.NoError(t, err)
		require.Equal(t, client.IDOf([]byte("all")), v.Object)
	}
	none, err := r.Assigned(ctx, "default")
	require.NoError(t, err)
	require.Empty(t, none)

	// THROUGH THE CACHE, the way every consumer reads.
	reg := InRegion(r, "default")
	p, err := reg.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	body, err := reg.Object(ctx, p.Object)
	require.NoError(t, err)
	require.Equal(t, "all", string(body))
	_, err = InRegion(r, "region-1").Resolve(ctx, "shop", "nope")
	require.ErrorIs(t, err, client.ErrNotPublished)
}

func TestViewsRefuseWhatAddressesNothing(t *testing.T) {
	r, store := newRegister(t)
	type testCase struct {
		views []client.View
		want  error
	}
	for _, tc := range []testCase{
		{[]client.View{{Destination: "", Compiled: []byte("x")}}, client.ErrNoDestination},
		{[]client.View{{Destination: "a/b", Compiled: []byte("x")}}, client.ErrSeparator},
		{[]client.View{{Destination: "region-1"}}, client.ErrEmptyObject},
	} {
		_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("x"), Views: tc.views})
		require.ErrorIs(t, err, tc.want)
	}
	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("x"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("1")}, {Destination: "region-1", Compiled: []byte("2")}}})
	require.ErrorContains(t, err, "two views for region-1")

	for _, call := range []func() error{
		func() error { _, err := r.ResolveView(ctx, "", "prod", "region-1"); return err },
		func() error { _, err := r.ResolveView(ctx, "shop", "", "region-1"); return err },
		func() error { _, err := r.ResolveView(ctx, "shop", "prod", ""); return err },
		func() error { _, _, err := r.Manifest(ctx, "", "prod"); return err },
		func() error { _, _, err := r.Manifest(ctx, "shop", ""); return err },
		func() error { _, err := r.Assigned(ctx, ""); return err },
	} {
		require.Error(t, call())
	}

	// A manifest that is present and unreadable is data loss, not "not published".
	store.m[objectKey("bad")] = []byte("manifest 1\nrevision x\n")
	store.m[manifestKey("shop", "prod", 9, "bad")] = nil
	_, err = r.ResolveView(ctx, "shop", "prod", "region-1")
	require.ErrorIs(t, err, client.ErrMalformedPointer)
	_, _, err = r.Manifest(ctx, "shop", "prod")
	require.ErrorIs(t, err, client.ErrMalformedPointer)
}

func TestManifestsRoundTrip(t *testing.T) {
	m := client.Manifest{Project: "p", Environment: "e", Revision: 7, Object: "o", Views: map[string]client.ObjectID{"b": "2", "a": "1"}}
	got, err := decodeManifest(encodeManifest(m))
	require.NoError(t, err)
	require.Equal(t, m, got)
	m.Whole, m.Views = true, map[string]client.ObjectID{}
	got, err = decodeManifest(encodeManifest(m))
	require.NoError(t, err)
	require.Equal(t, m, got)

	m.Hosts = map[string][]string{"": {"a.example.com", "b.example.com"}}
	got, err = decodeManifest(encodeManifest(m))
	require.NoError(t, err)
	require.Equal(t, m, got, "a whole publication's names")
	m.Whole, m.Views = false, map[string]client.ObjectID{"eu": "1"}
	m.Hosts = map[string][]string{"eu": {"x.eu.cloud"}, "us": {"x.us.cloud", "y.us.cloud"}}
	got, err = decodeManifest(encodeManifest(m))
	require.NoError(t, err)
	require.Equal(t, m, got, "each destination's names")

	m.Builds = map[string]string{"res-b": "decaf", "res-a": "c0ffee"}
	got, err = decodeManifest(encodeManifest(m))
	require.NoError(t, err)
	require.Equal(t, m, got, "what each built resource runs")
	require.Contains(t, string(encodeManifest(m)), "build res-a c0ffee\nbuild res-b decaf\n", "in one order")

	for _, bad := range []string{"", "nope", "manifest 1\nview a\n", "manifest 1\nwhat\n", "manifest 1\nproject p\n", "manifest 1\nrevision -1\nobject o\n", "manifest 1\nobject o\nhost eu \n", "manifest 1\nobject o\nhost \n", "manifest 1\nobject o\nbuild res\n", "manifest 1\nobject o\nbuild  c0ffee\n"} {
		_, err := decodeManifest([]byte(bad))
		require.ErrorIs(t, err, client.ErrMalformedPointer, "%q", bad)
	}
	require.True(t, strings.HasPrefix(string(encodeManifest(m)), "manifest 1\n"))
}

// A REVISION PINS WHAT EACH BUILT RESOURCE RUNS, and every read of the revision says
// so: the pointer, the manifest and a destination's view.
func TestARevisionPinsWhatItsResourcesRun(t *testing.T) {
	r, store := newRegister(t)
	pinned := map[string]string{"res": "c0ffee"}
	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("whole"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("region-1 view")}}, Builds: pinned})
	require.NoError(t, err)

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, pinned, p.Builds)
	m, _, err := r.Manifest(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, pinned, m.Builds)
	v, err := r.ResolveView(ctx, "shop", "prod", "region-1")
	require.NoError(t, err)
	require.Equal(t, pinned, v.Builds)

	// A CODE PUSH IS A REVISION OF ITS OWN, the same object pinning another commit.
	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("whole"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("region-1 view")}}, Builds: map[string]string{"res": "decaf"}})
	require.NoError(t, err)
	p, err = r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.EqualValues(t, 2, p.Revision)
	require.Equal(t, map[string]string{"res": "decaf"}, p.Builds)

	// A REVISION WHOSE MANIFEST HAS NOT ARRIVED pins nothing yet.
	_, id, err := r.Manifest(ctx, "shop", "prod")
	require.NoError(t, err)
	delete(store.m, manifestKey("shop", "prod", 2, id))
	p, err = r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.EqualValues(t, 2, p.Revision)
	require.Nil(t, p.Builds)

	for _, bad := range []map[string]string{{"": "c0ffee"}, {"res": ""}, {"res": "c0 ffee"}, {"a res": "c0ffee"}} {
		_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 3, Compiled: []byte("whole"), Builds: bad})
		require.ErrorIs(t, err, client.ErrNoBuild, "%v", bad)
	}
}

func TestViewsSayAStoreThatFails(t *testing.T) {
	broken := failing{MemStore: NewMemStore()}
	r, err := NewState(WithStore(&broken))
	require.NoError(t, err)
	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("x"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("v")}}})
	require.NoError(t, err)

	broken.list = true
	_, err = r.ResolveView(ctx, "shop", "prod", "region-1")
	require.ErrorIs(t, err, errFailing)
	_, _, err = r.Manifest(ctx, "shop", "prod")
	require.ErrorIs(t, err, errFailing)
	_, err = r.Assigned(ctx, "region-1")
	require.ErrorIs(t, err, errFailing)

	broken.list, broken.get = false, true
	_, err = r.ResolveView(ctx, "shop", "prod", "region-1")
	require.ErrorIs(t, err, errFailing)
	_, _, err = r.Manifest(ctx, "shop", "prod")
	require.ErrorIs(t, err, errFailing)
	_, err = r.Assigned(ctx, "region-1")
	require.ErrorIs(t, err, errFailing)

	broken.get, broken.put = false, true
	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("x"),
		Views: []client.View{{Destination: "region-1", Compiled: []byte("v2")}}})
	require.ErrorIs(t, err, errFailing)
}

var errFailing = errors.New("store unreachable")

type failing struct {
	*MemStore
	get, put, list bool
}

func (f *failing) Get(c context.Context, key string) ([]byte, bool, error) {
	if f.get {
		return nil, false, errFailing
	}
	return f.MemStore.Get(c, key)
}

func (f *failing) Put(c context.Context, key string, v []byte) error {
	if f.put {
		return errFailing
	}
	return f.MemStore.Put(c, key, v)
}

func (f *failing) List(c context.Context, prefix string) ([]string, error) {
	if f.list {
		return nil, errFailing
	}
	return f.MemStore.List(c, prefix)
}

// Each destination is handed the names it answers on, and a whole publication's
// pointer the names it was published with: a generated name is complete only there.
func TestADestinationIsHandedItsOwnNames(t *testing.T) {
	r, _ := newRegister(t)
	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("whole"),
		Hosts: []string{"a.eu.cloud", "a.us.cloud", "Shop.Example.com."},
		Views: []client.View{
			{Destination: "eu", Compiled: []byte("eu view"), Hosts: []string{"a.eu.cloud", "shop.example.com"}},
			{Destination: "us", Compiled: []byte("us view"), Hosts: []string{"A.us.cloud.", "shop.example.com"}},
		}})
	require.NoError(t, err)

	eu, err := r.ResolveView(ctx, "shop", "prod", "eu")
	require.NoError(t, err)
	require.Equal(t, []string{"a.eu.cloud", "shop.example.com"}, eu.Hosts)
	us, err := InRegion(r, "us").Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, []string{"a.us.cloud", "shop.example.com"}, us.Hosts, "canonical, as every name manifests keeps")

	m, _, err := r.Manifest(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, map[string][]string{"eu": eu.Hosts, "us": us.Hosts}, m.Hosts)

	pointer, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, []string{"a.eu.cloud", "a.us.cloud", "shop.example.com"}, pointer.Hosts)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("whole 2"), Hosts: []string{"b.cloud"}})
	require.NoError(t, err)
	whole, err := r.ResolveView(ctx, "shop", "prod", "anywhere")
	require.NoError(t, err)
	require.Equal(t, []string{"b.cloud"}, whole.Hosts, "every destination reads a whole publication's names")

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 3, Compiled: []byte("whole 3"),
		Views: []client.View{{Destination: "eu", Compiled: []byte("eu 3"), Hosts: []string{"bad/name"}}}})
	require.ErrorIs(t, err, client.ErrSeparator)
}
