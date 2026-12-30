package manifests

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/taubyte/tau/services/manifests/client"

	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

func newRegister(t *testing.T) (*State, *MemStore) {
	t.Helper()
	store := NewMemStore()
	r, err := NewState(WithStore(store))
	require.NoError(t, err)
	return r, store
}

func TestTheRuntimeReadsAPointerAndKeepsTheObject(t *testing.T) {
	r, _ := newRegister(t)
	compiled := []byte(`{"function":{"checkout":{"execution":{"memory":"32MB"}}}}`)

	id, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled})
	require.NoError(t, err)

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, id, p.Object)
	require.Equal(t, uint64(1), p.Revision)

	got, err := r.Object(ctx, p.Object)
	require.NoError(t, err)
	require.Equal(t, compiled, got)
}

func TestTheSameConfigurationIsTheSameObject(t *testing.T) {
	r, store := newRegister(t)
	compiled := []byte("the same bytes")

	first, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled})
	require.NoError(t, err)
	second, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: compiled})
	require.NoError(t, err)
	require.Equal(t, first, second)

	// Stored once: an object's key is its content. Each revision's manifest is an object
	// too.
	objects := 0
	for _, k := range store.Keys() {
		if len(k) > 2 && k[:2] == "o/" {
			if b, _, _ := store.Get(ctx, k); !bytes.HasPrefix(b, []byte("manifest 1\n")) {
				objects++
			}
		}
	}
	require.Equal(t, 1, objects, "republishing the same configuration stores nothing new")

	require.Equal(t, client.IDOf(compiled), first, "the id is the content address, not a counter")
}

func TestDifferentConfigurationsAreDifferentObjects(t *testing.T) {
	r, _ := newRegister(t)

	a, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("memory: 32MB")})
	require.NoError(t, err)
	b, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("memory: 64MB")})
	require.NoError(t, err)
	require.NotEqual(t, a, b)

	// The old object is still there, addressable, unchanged — which is what a
	// rollback needs and what a node still running the old revision reads.
	old, err := r.Object(ctx, a)
	require.NoError(t, err)
	require.Equal(t, []byte("memory: 32MB"), old)
}

func TestEnvironmentsAreIndependent(t *testing.T) {
	r, _ := newRegister(t)

	prod, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 5, Compiled: []byte("memory: 64MB")})
	require.NoError(t, err)
	staging, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "staging", Revision: 1, Compiled: []byte("memory: 8MB")})
	require.NoError(t, err)
	require.NotEqual(t, prod, staging)

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, prod, p.Object)
	require.Equal(t, uint64(5), p.Revision)

	s, err := r.Resolve(ctx, "shop", "staging")
	require.NoError(t, err)
	require.Equal(t, staging, s.Object)
	require.Equal(t, uint64(1), s.Revision, "and each environment counts its own deploys")
}

func TestProjectsAreIndependent(t *testing.T) {
	r, _ := newRegister(t)

	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop")})
	require.NoError(t, err)
	_, err = r.Publish(ctx, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog")})
	require.NoError(t, err)

	shop, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	got, err := r.Object(ctx, shop.Object)
	require.NoError(t, err)
	require.Equal(t, []byte("shop"), got)
}

// A PUBLISH SENT AGAIN by a caller that lost its answer is the publish made, not a
// stale one: only the very publication the environment holds is.
func TestAPublishSentAgainIsTheOneMade(t *testing.T) {
	r, _ := newRegister(t)
	p := client.Publication{Project: "shop", Environment: "prod", Revision: 7, Compiled: []byte("current"),
		Hosts: []string{"shop.example.com"}, Builds: map[string]string{"fn": "aaaa"},
		Views: []client.View{{Destination: "region-1", Compiled: []byte("current region-1"), Hosts: []string{"shop.example.com"}}}}
	id, err := r.Publish(ctx, p)
	require.NoError(t, err)

	again, err := r.Publish(ctx, p)
	require.NoError(t, err)
	require.Equal(t, id, again)

	other := p
	other.Hosts = []string{"shop.example.com", "www.shop.example.com"}
	_, err = r.Publish(ctx, other)
	require.ErrorIs(t, err, client.ErrStaleRevision, "other names at the same revision are not the publish made")
	other = p
	other.Builds = map[string]string{"fn": "bbbb"}
	_, err = r.Publish(ctx, other)
	require.ErrorIs(t, err, client.ErrStaleRevision, "other builds at the same revision are not the publish made")
	other = p
	other.Views = []client.View{{Destination: "region-2", Compiled: []byte("current region-2")}}
	_, err = r.Publish(ctx, other)
	require.ErrorIs(t, err, client.ErrStaleRevision, "other views at the same revision are not the publish made")
}

func TestALateArrivalCannotRollAnEnvironmentBack(t *testing.T) {
	r, _ := newRegister(t)

	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 7, Compiled: []byte("current")})
	require.NoError(t, err)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 3, Compiled: []byte("stale, arriving late")})
	require.ErrorIs(t, err, client.ErrStaleRevision)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 7, Compiled: []byte("the same revision again")})
	require.ErrorIs(t, err, client.ErrStaleRevision, "the same revision is not forward either")

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(7), p.Revision)
	got, _ := r.Object(ctx, p.Object)
	require.Equal(t, []byte("current"), got, "nothing moved")
}

func TestARollbackIsAForwardPublish(t *testing.T) {
	r, _ := newRegister(t)
	tuesday := []byte("the good one")

	good, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: tuesday})
	require.NoError(t, err)
	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("the bad one")})
	require.NoError(t, err)

	back, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 3, Compiled: tuesday})
	require.NoError(t, err)
	require.Equal(t, good, back, "the same configuration is the same object, so nothing is re-stored")

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(3), p.Revision, "and the revision moved forward")
	require.Equal(t, good, p.Object)
}

func TestNothingPublishedIsSaidPlainly(t *testing.T) {
	r, _ := newRegister(t)

	_, err := r.Resolve(ctx, "shop", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)
	require.Contains(t, err.Error(), "shop/prod", "a caller needs to know which one")
}

func TestAnUnknownObjectIsSaidPlainly(t *testing.T) {
	r, _ := newRegister(t)

	_, err := r.Object(ctx, "")
	require.ErrorIs(t, err, client.ErrNoObject)

	_, err = r.Object(ctx, client.IDOf([]byte("never published")))
	require.ErrorIs(t, err, client.ErrNoObject)
}

func TestANameMayNotContainTheSeparator(t *testing.T) {
	r, _ := newRegister(t)

	_, err := r.Publish(ctx, client.Publication{Project: "a/prod", Environment: "prod", Revision: 1, Compiled: []byte("x")})
	require.ErrorIs(t, err, client.ErrSeparator)

	_, err = r.Publish(ctx, client.Publication{Project: "a", Environment: "prod/prod", Revision: 1, Compiled: []byte("x")})
	require.ErrorIs(t, err, client.ErrSeparator)

	_, err = r.Resolve(ctx, "a/prod", "prod")
	require.ErrorIs(t, err, client.ErrSeparator)

	// And the collision it prevents, demonstrated: the two legal spellings do
	// not meet.
	_, err = r.Publish(ctx, client.Publication{Project: "a", Environment: "prod", Revision: 1, Compiled: []byte("first")})
	require.NoError(t, err)
	_, err = r.Resolve(ctx, "a", "prod")
	require.NoError(t, err)
}

func TestPublishRefusesWhatCannotBeAddressed(t *testing.T) {
	r, _ := newRegister(t)

	_, err := r.Publish(ctx, client.Publication{Project: "", Environment: "prod", Revision: 1, Compiled: []byte("x")})
	require.ErrorIs(t, err, client.ErrNoProject)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "", Revision: 1, Compiled: []byte("x")})
	require.ErrorIs(t, err, client.ErrNoEnvironment)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: nil})
	require.ErrorIs(t, err, client.ErrEmptyObject)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte{}})
	require.ErrorIs(t, err, client.ErrEmptyObject)

	_, err = r.Resolve(ctx, "", "prod")
	require.ErrorIs(t, err, client.ErrNoProject)
	_, err = r.Resolve(ctx, "shop", "")
	require.ErrorIs(t, err, client.ErrNoEnvironment)
}

func TestTheObjectIsWrittenBeforeThePointer(t *testing.T) {
	store := &orderedStore{MemStore: NewMemStore()}
	r, err := NewState(WithStore(store))
	require.NoError(t, err)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("compiled")})
	require.NoError(t, err)

	first, last := store.writes[0], store.writes[len(store.writes)-1]
	require.True(t, strings.HasPrefix(first, "o/"), "the object went first, got %q", first)
	require.True(t, strings.HasPrefix(last, "p/"), "the pointer went last, got %q", last)
}

func TestAFailedObjectWriteMovesNothing(t *testing.T) {
	store := &failingStore{MemStore: NewMemStore(), failOn: "o/"}
	r, err := NewState(WithStore(store))
	require.NoError(t, err)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("compiled")})
	require.Error(t, err)

	_, err = r.Resolve(ctx, "shop", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished, "nothing points at the object that was never stored")
}

func TestAFailedPointerWriteIsReported(t *testing.T) {
	store := &failingStore{MemStore: NewMemStore(), failOn: "p/"}
	r, err := NewState(WithStore(store))
	require.NoError(t, err)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("compiled")})
	require.Error(t, err)
	require.Contains(t, err.Error(), "shop/prod")
}

func TestAMalformedPointerIsNotAnUnpublishedOne(t *testing.T) {
	for _, row := range []string{"not-a-pointer", "1/abc", revisionSegment(1), "notanumber0000000000/abc", revisionSegment(1) + "/abc/extra"} {
		r, store := newRegister(t)
		require.NoError(t, store.Put(ctx, pointersOf("shop", "prod")+row, nil))

		_, err := r.Resolve(ctx, "shop", "prod")
		require.ErrorIs(t, err, client.ErrMalformedPointer, "row %q", row)
		require.NotErrorIs(t, err, client.ErrNotPublished)
	}
}

func TestAPointerWhoseObjectHasNotArrivedIsNotCurrent(t *testing.T) {
	r, store := newRegister(t)
	publishState(t, r, "shop", "prod", 1)
	require.NoError(t, store.Put(ctx, pointerKey("shop", "prod", 2, client.IDOf([]byte("still on its way"))), nil))

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(1), p.Revision, "the newest revision whose object is here")

	fresh, store := newRegister(t)
	require.NoError(t, store.Put(ctx, pointerKey("shop", "prod", 1, client.IDOf([]byte("still on its way"))), nil))
	_, err = fresh.Resolve(ctx, "shop", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished, "a pointer alone is not yet a deployment")
}

func TestTwoObjectsAtOneRevisionResolveToTheLowest(t *testing.T) {
	r, store := newRegister(t)
	a, b := []byte("one"), []byte("two")
	for _, c := range [][]byte{a, b} {
		require.NoError(t, store.Put(ctx, objectKey(client.IDOf(c)), c))
		require.NoError(t, store.Put(ctx, pointerKey("shop", "prod", 7, client.IDOf(c)), nil))
	}

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, client.Pointer{Object: min(client.IDOf(a), client.IDOf(b)), Revision: 7}, p)
}

func TestAPointerWhoseObjectCannotBeLookedForSaysSo(t *testing.T) {
	store := &objectsUnreadable{NewMemStore()}
	require.NoError(t, store.Put(ctx, pointerKey("shop", "prod", 1, client.IDOf([]byte("x"))), nil))
	r, err := NewState(WithStore(store))
	require.NoError(t, err)

	_, err = r.Resolve(ctx, "shop", "prod")
	require.Error(t, err)
	require.NotErrorIs(t, err, client.ErrNotPublished)
}

// objectsUnreadable fails only reads of objects.
type objectsUnreadable struct{ *MemStore }

func (s *objectsUnreadable) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if strings.HasPrefix(key, objectPrefix) {
		return nil, false, errors.New("the store is unreachable")
	}
	return s.MemStore.Get(ctx, key)
}

func TestAPublishRepairsAMalformedPointer(t *testing.T) {
	r, store := newRegister(t)
	require.NoError(t, store.Put(ctx, pointersOf("shop", "prod")+"garbage", nil))

	_, err := r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("compiled")})
	require.NoError(t, err)

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(1), p.Revision)
}

func TestAnUnreachableStoreSaysSo(t *testing.T) {
	r, err := NewState(WithStore(&unreadableStore{NewMemStore()}))
	require.NoError(t, err)

	_, err = r.Resolve(ctx, "shop", "prod")
	require.Error(t, err)
	require.NotErrorIs(t, err, client.ErrNotPublished)

	_, err = r.Object(ctx, client.IDOf([]byte("x")))
	require.Error(t, err)
	require.NotErrorIs(t, err, client.ErrNoObject)

	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("compiled")})
	require.Error(t, err, "a publish cannot check the revision it must beat")
}

func TestConcurrentPublishesToOneEnvironmentPickOneWinner(t *testing.T) {
	r, _ := newRegister(t)

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(rev int) {
			defer wg.Done()
			r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: uint64(rev + 1), Compiled: fmt.Appendf(nil, "revision %d", rev+1)})
		}(i)
	}
	wg.Wait()

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(20), p.Revision, "the highest revision is what stands")

	got, err := r.Object(ctx, p.Object)
	require.NoError(t, err)
	require.Equal(t, []byte("revision 20"), got, "and the object matches the revision that won")
}

func TestNewStateRefusesNoStore(t *testing.T) {
	_, err := NewState()
	require.Error(t, err)

	_, err = NewState(WithStore(nil))
	require.Error(t, err)
}

func TestTheMemStoreDoesNotAliasItsCaller(t *testing.T) {
	s := NewMemStore()
	val := []byte("original")
	require.NoError(t, s.Put(ctx, "k", val))
	val[0] = 'X'

	got, ok, err := s.Get(ctx, "k")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("original"), got)

	got[0] = 'Y'
	again, _, err := s.Get(ctx, "k")
	require.NoError(t, err)
	require.Equal(t, []byte("original"), again)

	_, ok, err = s.Get(ctx, "missing")
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, []string{"k"}, s.Keys())
}

type orderedStore struct {
	*MemStore
	mu     sync.Mutex
	writes []string
}

func (s *orderedStore) Put(ctx context.Context, key string, value []byte) error {
	s.mu.Lock()
	s.writes = append(s.writes, key)
	s.mu.Unlock()
	return s.MemStore.Put(ctx, key, value)
}

type failingStore struct {
	*MemStore
	failOn string
}

func (s *failingStore) Put(ctx context.Context, key string, value []byte) error {
	if strings.HasPrefix(key, s.failOn) {
		return errors.New("the store refused")
	}
	return s.MemStore.Put(ctx, key, value)
}

// unreadableStore answers every read with a failure, which is what a store on
// the other side of an unreachable swarm looks like.
type unreadableStore struct{ *MemStore }

func (s *unreadableStore) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, errors.New("the store is unreachable")
}

func (s *unreadableStore) List(context.Context, string) ([]string, error) {
	return nil, errors.New("the store is unreachable")
}

func TestEnvironments(t *testing.T) {
	r, _ := newRegister(t)

	for _, env := range []string{"production", "staging", "preview"} {
		_, err := r.Publish(ctx, client.Publication{
			Project: "shop", Environment: env, Revision: 1,
			Compiled: []byte(`{"object":{"id":"` + env + `"}}`),
		})
		require.NoError(t, err)
	}
	// Another project's deployments are not this one's.
	_, err := r.Publish(ctx, client.Publication{
		Project: "other", Environment: "production", Revision: 1,
		Compiled: []byte(`{"object":{"id":"x"}}`),
	})
	require.NoError(t, err)

	got, err := r.Environments(ctx, "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"preview", "production", "staging"}, got)

	got, err = r.Environments(ctx, "other")
	require.NoError(t, err)
	require.Equal(t, []string{"production"}, got)
}

func TestEnvironmentsOfAProjectNobodyPublished(t *testing.T) {
	r, _ := newRegister(t)
	got, err := r.Environments(ctx, "never-deployed")
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestOneProjectDoesNotCollectAnothersDeployments(t *testing.T) {
	r, _ := newRegister(t)

	type testCase struct{ project, environment string }
	for _, p := range []testCase{
		{"shop", "production"},
		{"shopfront", "production"},
		{"shopfront", "staging"},
	} {
		_, err := r.Publish(ctx, client.Publication{
			Project: p.project, Environment: p.environment, Revision: 1,
			Compiled: []byte(`{"object":{"id":"` + p.project + p.environment + `"}}`),
		})
		require.NoError(t, err)
	}

	got, err := r.Environments(ctx, "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"production"}, got)

	got, err = r.Environments(ctx, "shopfront")
	require.NoError(t, err)
	require.Equal(t, []string{"production", "staging"}, got)
}

func TestEnvironmentsRefusesWhatIsNotAProject(t *testing.T) {
	r, _ := newRegister(t)

	// An empty project is the caller's mistake, not data loss.
	_, err := r.Environments(ctx, "")
	require.ErrorIs(t, err, client.ErrNoProject)

	_, err = r.Environments(ctx, "shop"+sep+"prod")
	require.ErrorIs(t, err, client.ErrSeparator)
}

func TestEnvironmentsWhenTheStoreCannotLook(t *testing.T) {
	r, err := NewState(WithStore(unlistable{NewMemStore()}))
	require.NoError(t, err)

	_, err = r.Environments(ctx, "shop")
	require.ErrorContains(t, err, "the store is unreachable")
}

type unlistable struct{ *MemStore }

func (unlistable) List(context.Context, string) ([]string, error) {
	return nil, errors.New("the store is unreachable")
}
