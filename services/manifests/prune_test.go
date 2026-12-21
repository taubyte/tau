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

// keeping is a fixed count of revisions to keep, or a count that cannot be read.
type keeping struct {
	n   int
	err error
}

func (k keeping) Kept(context.Context) (int, error) { return k.n, k.err }

func pruning(t *testing.T, k Kept, clock Clock) (*State, *MemStore) {
	t.Helper()
	store := NewMemStore()
	opts := []StateOption{WithStore(store), WithKept(k)}
	if clock != nil {
		opts = append(opts, WithClock(clock))
	}
	r, err := NewState(opts...)
	require.NoError(t, err)
	return r, store
}

func keysUnder(t *testing.T, s *MemStore, prefix string) []string {
	t.Helper()
	keys, err := s.List(ctx, prefix)
	require.NoError(t, err)
	return keys
}

func revisionsOf(t *testing.T, s *MemStore, prefix string) []uint64 {
	t.Helper()
	var out []uint64
	r := &State{store: s}
	entries, err := r.entriesUnder(ctx, prefix)
	require.NoError(t, err)
	for _, e := range entries {
		out = append(out, e.revision)
	}
	return out
}

func TestAPublishKeepsTheRegionsCountOfRevisions(t *testing.T) {
	r, store := pruning(t, keeping{n: 3}, nil)
	for rev := uint64(1); rev <= 5; rev++ {
		_, err := r.Publish(ctx, client.Publication{
			Project: "shop", Environment: "prod", Revision: rev,
			Compiled: []byte{byte(rev)}, Hosts: []string{"shop.example.com"},
			Views: []client.View{{Destination: "eu", Compiled: []byte{byte(rev), 'v'}}},
		})
		require.NoError(t, err)
	}

	require.Equal(t, []uint64{5, 4, 3}, revisionsOf(t, store, pointersOf("shop", "prod")))
	require.Equal(t, []uint64{5, 4, 3}, revisionsOf(t, store, manifestPrefix+"shop/prod/"))
	require.Equal(t, []uint64{5, 4, 3}, revisionsOf(t, store, destinationPrefix+"eu/shop/prod/"))
	require.Len(t, keysUnder(t, store, claimsOn("shop.example.com")), 3)

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(5), p.Revision)
	got, err := r.Object(ctx, client.IDOf([]byte{1}))
	require.NoError(t, err, "a compiled object stays, since a later revision may name it")
	require.Equal(t, []byte{1}, got)
}

func TestNoCountKeepsEveryRevision(t *testing.T) {
	for _, k := range []Kept{keeping{n: 0}, keeping{err: errors.New("cm is away")}} {
		r, store := pruning(t, k, nil)
		for rev := uint64(1); rev <= 4; rev++ {
			publishState(t, r, "shop", "prod", rev)
		}
		require.Equal(t, []uint64{4, 3, 2, 1}, revisionsOf(t, store, pointersOf("shop", "prod")))
	}
}

// Ownership is the earliest claim of the run of revisions naming the name, so pruning
// the oldest ones must not make a later rival the owner.
func TestPruningKeepsWhoOwnsAName(t *testing.T) {
	clock := &clockAt{at: time.Unix(100, 0)}
	r, store := pruning(t, keeping{n: 2}, clock)
	publishState(t, r, "shop", "prod", 1, "shop.example.com")

	// A rival that published on another node between shop's first and second revision.
	clock.at = time.Unix(150, 0)
	rival, err := NewState(WithStore(store), WithClock(clock))
	require.NoError(t, err)
	rivalID := client.IDOf([]byte("blog"))
	require.NoError(t, store.Put(ctx, objectKey(rivalID), []byte("blog")))
	require.NoError(t, store.Put(ctx, claimKey("shop.example.com", "blog", "prod", 1, rivalID, uint64(time.Unix(150, 0).UnixNano())), nil))
	require.NoError(t, store.Put(ctx, pointerKey("blog", "prod", 1, rivalID), []byte("shop.example.com")))

	for rev := uint64(2); rev <= 4; rev++ {
		clock.at = time.Unix(int64(100+100*rev), 0)
		publishState(t, r, "shop", "prod", rev, "shop.example.com")
	}
	require.Equal(t, []uint64{4, 3}, revisionsOf(t, store, pointersOf("shop", "prod")))

	project, _, err := rival.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project, "shop has answered on it since before blog claimed it")
}

func TestAPruneThatCannotListIsLeftToTheNextPublish(t *testing.T) {
	store := &listsOnce{MemStore: NewMemStore()}
	r, err := NewState(WithStore(store), WithKept(keeping{n: 1}))
	require.NoError(t, err)
	for rev := uint64(1); rev <= 2; rev++ {
		publishState(t, r, "shop", "prod", rev)
	}
	store.broken = true
	publishState(t, r, "shop", "prod", 3)
	store.broken = false
	publishState(t, r, "shop", "prod", 4)
	require.Equal(t, []uint64{4}, revisionsOf(t, store.MemStore, pointersOf("shop", "prod")))
}

// listsOnce fails a pointer listing made while broken, after the publish's own reads.
type listsOnce struct {
	*MemStore
	broken bool
	lists  int
}

func (s *listsOnce) List(ctx context.Context, prefix string) ([]string, error) {
	if s.broken && strings.HasPrefix(prefix, pointerPrefix) {
		s.lists++
		if s.lists > 1 {
			return nil, errors.New("listing failed")
		}
	}
	return s.MemStore.List(ctx, prefix)
}

func TestWithKeptRefusesNone(t *testing.T) {
	_, err := NewState(WithStore(NewMemStore()), WithKept(nil))
	require.Error(t, err)
}
