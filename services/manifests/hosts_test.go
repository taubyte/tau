package manifests

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/services/manifests/client"
)

func publishState(t *testing.T, r *State, project, environment string, revision uint64, hosts ...string) {
	t.Helper()
	_, err := r.Publish(ctx, client.Publication{
		Project: project, Environment: environment, Revision: revision,
		Compiled: []byte(project + "/" + environment), Hosts: hosts,
	})
	require.NoError(t, err)
}

func TestAGatewayAsksWhoseNameThisIs(t *testing.T) {
	r, _ := newRegister(t)
	publishState(t, r, "shop", "prod", 1, "shop.example.com", "api.example.com")

	project, environment, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project)
	require.Equal(t, "prod", environment)

	_, _, err = r.ResolveHost(ctx, "nobody.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)

	_, _, err = r.ResolveHost(ctx, "")
	require.ErrorIs(t, err, client.ErrNoHost)
}

func TestANameIsMatchedHoweverItWasTyped(t *testing.T) {
	r, _ := newRegister(t)
	publishState(t, r, "shop", "prod", 1, "Shop.Example.COM")

	for _, typed := range []string{"shop.example.com", "SHOP.EXAMPLE.COM", " Shop.example.com "} {
		project, _, err := r.ResolveHost(ctx, typed)
		require.NoError(t, err, typed)
		require.Equal(t, "shop", project)
	}
}

func TestFirstClaimWins(t *testing.T) {
	r, _ := newRegister(t)
	publishState(t, r, "shop", "prod", 1, "shop.example.com")

	_, err := r.Publish(ctx, client.Publication{
		Project: "impostor", Environment: "prod", Revision: 1,
		Compiled: []byte("x"), Hosts: []string{"shop.example.com"},
	})
	require.ErrorIs(t, err, client.ErrHostClaimed)

	// And the refusal left nothing behind: the impostor's environment is not
	// published, and the name still answers for its owner.
	_, err = r.Resolve(ctx, "impostor", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)

	project, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project)
}

func TestOneEnvironmentDoesNotTakeAnothersName(t *testing.T) {
	r, _ := newRegister(t)
	publishState(t, r, "shop", "prod", 1, "shop.example.com")

	_, err := r.Publish(ctx, client.Publication{
		Project: "shop", Environment: "staging", Revision: 1,
		Compiled: []byte("x"), Hosts: []string{"shop.example.com"},
	})
	require.ErrorIs(t, err, client.ErrHostClaimed)
}

func TestARepublishReleasesWhatItDropped(t *testing.T) {
	r, _ := newRegister(t)
	publishState(t, r, "shop", "prod", 1, "shop.example.com", "old.example.com")
	publishState(t, r, "shop", "prod", 2, "shop.example.com", "new.example.com")

	project, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project)

	_, _, err = r.ResolveHost(ctx, "new.example.com")
	require.NoError(t, err)

	_, _, err = r.ResolveHost(ctx, "old.example.com")
	require.ErrorIs(t, err, client.ErrNoHost, "the name it dropped is free")

	// Free enough that somebody else can take it, which is the point.
	publishState(t, r, "blog", "prod", 1, "old.example.com")
	project, _, err = r.ResolveHost(ctx, "old.example.com")
	require.NoError(t, err)
	require.Equal(t, "blog", project)
}

func TestNoNameIsTakenIfOneIsRefused(t *testing.T) {
	r, _ := newRegister(t)
	publishState(t, r, "shop", "prod", 1, "taken.example.com")

	_, err := r.Publish(ctx, client.Publication{
		Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("x"),
		Hosts: []string{"free.example.com", "taken.example.com"},
	})
	require.ErrorIs(t, err, client.ErrHostClaimed)

	_, _, err = r.ResolveHost(ctx, "free.example.com")
	require.ErrorIs(t, err, client.ErrNoHost, "nothing was claimed")
}

func TestPublishingNoNamesIsOrdinary(t *testing.T) {
	r, _ := newRegister(t)
	publishState(t, r, "shop", "prod", 1)

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(1), p.Revision)
}

func TestBlankNamesAreDropped(t *testing.T) {
	r, store := newRegister(t)
	publishState(t, r, "shop", "prod", 1, "", "   ", "real.example.com")

	var claims []string
	for _, k := range store.Keys() {
		if strings.HasPrefix(k, hostPrefix) {
			claims = append(claims, k)
		}
	}
	require.Len(t, claims, 1)
	require.True(t, strings.HasPrefix(claims[0], claimsOn("real.example.com")), claims[0])
	_, _, err := r.ResolveHost(ctx, "real.example.com")
	require.NoError(t, err)
}

func TestANameMayNotHoldTheSeparator(t *testing.T) {
	r, _ := newRegister(t)
	_, err := r.Publish(ctx, client.Publication{
		Project: "shop", Environment: "prod", Revision: 1,
		Compiled: []byte("x"), Hosts: []string{"shop.example.com/prod/blog"},
	})
	require.ErrorIs(t, err, client.ErrSeparator)

	_, _, err = r.ResolveHost(ctx, "shop.example.com/prod")
	require.ErrorIs(t, err, client.ErrNoHost)
}

func TestAClaimRowThatIsNotAClaimIsIgnored(t *testing.T) {
	r, store := newRegister(t)
	for _, rest := range []string{"shop", "shop/prod", "shop/prod/1/abc", "shop/prod/notanumber0000000000/abc", "/prod/" + revisionSegment(1) + "/abc",
		"shop/prod/" + revisionSegment(1) + "/abc", "shop/prod/" + revisionSegment(1) + "/abc/1", "shop/prod/" + revisionSegment(1) + "/abc/notanumber0000000000"} {
		require.NoError(t, store.Put(ctx, claimsOn("shop.example.com")+rest, []byte("1")))
	}
	_, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(t, err, client.ErrNoHost)
}

func TestAPointerListedAndGoneIsNotAFreeName(t *testing.T) {
	store := &vanishingPointers{MemStore: NewMemStore()}
	r, err := NewState(WithStore(store))
	require.NoError(t, err)
	publishState(t, r, "shop", "prod", 1, "shop.example.com")
	// the current revision's claim row is still on its way, so its pointer is read
	v2 := client.IDOf([]byte("v2"))
	require.NoError(t, store.Put(ctx, objectKey(v2), []byte("v2")))
	require.NoError(t, store.Put(ctx, pointerKey("shop", "prod", 2, v2), []byte("shop.example.com")))

	store.gone = true
	_, _, err = r.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(t, err, client.ErrMalformedPointer)

	store.gone, store.broken = false, true
	_, _, err = r.ResolveHost(ctx, "shop.example.com")
	require.Error(t, err)
	require.NotErrorIs(t, err, client.ErrNoHost)
}

// vanishingPointers lists every pointer row and then, when told, cannot find or
// cannot read one.
type vanishingPointers struct {
	*MemStore
	gone, broken bool
}

func (s *vanishingPointers) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if strings.HasPrefix(key, pointerPrefix) {
		switch {
		case s.gone:
			return nil, false, nil
		case s.broken:
			return nil, false, errors.New("the store is unreachable")
		}
	}
	return s.MemStore.Get(ctx, key)
}

// A claimant whose pointer cannot be read claims nothing when every claim it made is
// later than the owner's, and leaves the name unanswered when it might be the owner.
func TestAClaimantWithABrokenPointer(t *testing.T) {
	clock := &clockAt{at: time.Unix(100, 0)}
	store := NewMemStore()
	r, err := NewState(WithStore(store), WithClock(clock))
	require.NoError(t, err)
	publishState(t, r, "shop", "prod", 1, "shop.example.com")
	require.NoError(t, store.Put(ctx, claimKey("shop.example.com", "blog", "prod", 1, client.IDOf([]byte("x")), uint64(time.Unix(200, 0).UnixNano())), nil))
	require.NoError(t, store.Put(ctx, pointersOf("blog", "prod")+"garbage", nil))

	project, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project, "a later claimant's broken rows do not take the owner's name")
	clock.at = time.Unix(300, 0)
	publishState(t, r, "shop", "prod", 2, "shop.example.com")

	require.NoError(t, store.Put(ctx, claimKey("shop.example.com", "blog", "prod", 1, client.IDOf([]byte("x")), 1), nil))
	_, _, err = r.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(t, err, client.ErrMalformedPointer, "a claimant that may be the owner is not passed over")

	require.NoError(t, store.Put(ctx, claimKey("lone.example.com", "blog", "prod", 1, client.IDOf([]byte("x")), 1), nil))
	_, _, err = r.ResolveHost(ctx, "lone.example.com")
	require.ErrorIs(t, err, client.ErrMalformedPointer, "nor read as a free name")
}

func TestAClaimWhosePointerNeverLandedTakesNothing(t *testing.T) {
	r, store := newRegister(t)
	require.NoError(t, store.Put(ctx, claimKey("shop.example.com", "shop", "prod", 1, client.IDOf([]byte("x")), 1), nil))

	_, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(t, err, client.ErrNoHost, "a claim counts once its revision is current")

	publishState(t, r, "blog", "prod", 1, "shop.example.com")
	project, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "blog", project)
}

// clockAt is a clock that says what it is set to.
type clockAt struct{ at time.Time }

func (c *clockAt) Now() time.Time { return c.at }

func TestAKeptNameKeepsWhenItWasClaimed(t *testing.T) {
	clock := &clockAt{at: time.Unix(100, 0)}
	store := NewMemStore()
	r, err := NewState(WithStore(store), WithClock(clock))
	require.NoError(t, err)
	publishState(t, r, "shop", "prod", 1, "shop.example.com")

	blog := client.IDOf([]byte("blog"))
	require.NoError(t, store.Put(ctx, objectKey(blog), []byte("blog")))
	require.NoError(t, store.Put(ctx, claimKey("shop.example.com", "blog", "prod", 1, blog, uint64(time.Unix(150, 0).UnixNano())), nil))
	require.NoError(t, store.Put(ctx, pointerKey("blog", "prod", 1, blog), []byte("shop.example.com")))

	clock.at = time.Unix(200, 0)
	publishState(t, r, "shop", "prod", 2, "shop.example.com")
	project, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project, "a republish does not move its claim behind one made since")

	clock.at = time.Unix(300, 0)
	publishState(t, r, "shop", "prod", 3, "other.example.com")
	project, _, err = r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "blog", project, "a name its owner dropped goes to the next claim")
	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 4,
		Compiled: []byte("v4"), Hosts: []string{"shop.example.com"}})
	require.ErrorIs(t, err, client.ErrHostClaimed, "and its first claim does not take it back")
}

func TestTheEarliestClaimOwnsAName(t *testing.T) {
	r, store := newRegister(t)
	claimAt := func(project string, at uint64) {
		t.Helper()
		compiled := []byte(project)
		id := client.IDOf(compiled)
		require.NoError(t, store.Put(ctx, objectKey(id), compiled))
		require.NoError(t, store.Put(ctx, claimKey("shop.example.com", project, "prod", 1, id, at), nil))
		require.NoError(t, store.Put(ctx, pointerKey(project, "prod", 1, id), []byte("shop.example.com")))
	}
	claimAt("late", 20)
	claimAt("early", 10)
	claimAt("tied", 10)

	project, _, err := r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "early", project, "earliest first, then the lowest claimant")

	_, err = r.Publish(ctx, client.Publication{Project: "late", Environment: "prod", Revision: 2,
		Compiled: []byte("late 2"), Hosts: []string{"shop.example.com"}})
	require.ErrorIs(t, err, client.ErrHostClaimed, "a claimant that lost is told so when it next publishes")

	publishState(t, r, "early", "prod", 2)
	project, _, err = r.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "tied", project, "the owner dropping it hands it to the next claim")
}

func TestWithClockRefusesNone(t *testing.T) {
	_, err := NewState(WithStore(NewMemStore()), WithClock(nil))
	require.Error(t, err)
}

func TestAnUnreachableStoreDoesNotReadAsAFreeName(t *testing.T) {
	r, err := NewState(WithStore(&unreadableStore{NewMemStore()}))
	require.NoError(t, err)

	_, _, err = r.ResolveHost(ctx, "shop.example.com")
	require.Error(t, err)
	require.NotErrorIs(t, err, client.ErrNoHost)

	_, err = r.Publish(ctx, client.Publication{
		Project: "shop", Environment: "prod", Revision: 1,
		Compiled: []byte("x"), Hosts: []string{"shop.example.com"},
	})
	require.Error(t, err)
}

func TestAFailedClaimWriteMovesNothing(t *testing.T) {
	store := &failingStore{MemStore: NewMemStore(), failOn: hostPrefix}
	r, err := NewState(WithStore(store))
	require.NoError(t, err)

	_, err = r.Publish(ctx, client.Publication{
		Project: "shop", Environment: "prod", Revision: 1,
		Compiled: []byte("x"), Hosts: []string{"shop.example.com"},
	})
	require.Error(t, err)

	_, err = r.Resolve(ctx, "shop", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)
}

func TestAReleaseWritesNothing(t *testing.T) {
	store := &failingStore{MemStore: NewMemStore(), failOn: "nothing/"}
	r, err := NewState(WithStore(store))
	require.NoError(t, err)
	publishState(t, r, "shop", "prod", 1, "old.example.com")

	store.failOn = claimsOn("old.example.com")
	publishState(t, r, "shop", "prod", 2, "new.example.com")

	_, _, err = r.ResolveHost(ctx, "old.example.com")
	require.ErrorIs(t, err, client.ErrNoHost, "dropping a name is the new revision not claiming it")
}
