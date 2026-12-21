package objectcache

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gotest.tools/v3/assert"
)

type name string

func (n name) Compare(o name) int { return strings.Compare(string(n), string(o)) }

type ref struct {
	object   string
	revision uint64
}

func (r ref) Address() string { return r.object }

// fakeSource answers the two reads a cache makes and counts them.
type fakeSource struct {
	mu sync.Mutex

	pointers map[name]ref
	objects  map[string][]byte

	resolves int
	fetches  int

	// hold, when set, blocks every Object call until it is closed: the only way to
	// have two readers inside one fetch at once.
	hold chan struct{}

	resolveErr error
	objectErr  error
}

func (f *fakeSource) Resolve(ctx context.Context, at name) (ref, error) {
	f.mu.Lock()
	f.resolves++
	f.mu.Unlock()
	if f.resolveErr != nil {
		return ref{}, f.resolveErr
	}
	p, ok := f.pointers[at]
	if !ok {
		return ref{}, errors.New("no such key")
	}
	return p, nil
}

func (f *fakeSource) Object(ctx context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	f.fetches++
	f.mu.Unlock()
	if f.hold != nil {
		<-f.hold
	}
	if f.objectErr != nil {
		return nil, f.objectErr
	}
	b, ok := f.objects[id]
	if !ok {
		return nil, errors.New("no such object")
	}
	return b, nil
}

func (f *fakeSource) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.resolves, f.fetches
}

// put writes an object addressed by its body and points a key at it.
func (f *fakeSource) put(at name, body string, revision uint64) {
	if f.pointers == nil {
		f.pointers = map[name]ref{}
		f.objects = map[string][]byte{}
	}
	f.objects[body] = []byte(body)
	f.pointers[at] = ref{object: body, revision: revision}
}

func asString(b []byte) (string, error) { return string(b), nil }

func newCache(t *testing.T, source *fakeSource, opts ...Option) *Cache[name, string, ref, string] {
	t.Helper()
	c, err := New[name, string, ref](source, asString, opts...)
	assert.NilError(t, err)
	return c
}

func TestACacheNeedsSomethingToReadFromAndAWayToReadIt(t *testing.T) {
	_, err := New[name, string, ref, string](nil, asString)
	assert.ErrorIs(t, err, ErrNoSource)

	_, err = New[name, string, ref, string](&fakeSource{}, nil)
	assert.ErrorIs(t, err, ErrNoParse)
}

func TestACacheThatHoldsNothingIsRefused(t *testing.T) {
	_, err := New[name, string, ref](&fakeSource{}, asString, WithMax(0))
	assert.ErrorContains(t, err, "holds nothing")
}

// The pointer is asked of the source every time, and the object it names is fetched
// once.
func TestAPointerIsAskedEveryTimeAndAnObjectOnce(t *testing.T) {
	src := &fakeSource{}
	src.put("shop", "one", 1)
	c := newCache(t, src)

	body, pointer, err := c.At(t.Context(), "shop")
	assert.NilError(t, err)
	assert.Equal(t, body, "one")
	assert.Equal(t, pointer.revision, uint64(1))

	_, _, err = c.At(t.Context(), "shop")
	assert.NilError(t, err)
	resolves, fetches := src.counts()
	assert.Equal(t, resolves, 2)
	assert.Equal(t, fetches, 1)

	src.put("shop", "two", 2)
	body, pointer, err = c.At(t.Context(), "shop")
	assert.NilError(t, err)
	assert.Equal(t, body, "two")
	assert.Equal(t, pointer.revision, uint64(2), "a move is served the moment the source answers with it")
}

func TestOneFetchServesEveryReaderThatWantedItAtTheSameInstant(t *testing.T) {
	src := &fakeSource{hold: make(chan struct{})}
	src.put("shop", "one", 1)
	c := newCache(t, src)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, _, err := c.At(t.Context(), "shop")
			assert.NilError(t, err)
			assert.Equal(t, body, "one")
		}()
	}

	for {
		if _, fetches := src.counts(); fetches > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	for {
		if resolves, _ := src.counts(); resolves == 8 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(src.hold)
	wg.Wait()

	_, fetches := src.counts()
	assert.Equal(t, fetches, 1)
}

func TestAFailedLoadIsNotRemembered(t *testing.T) {
	src := &fakeSource{}
	src.put("shop", "one", 1)
	src.objectErr = errors.New("source unreachable")
	c := newCache(t, src)

	_, _, err := c.At(t.Context(), "shop")
	assert.ErrorContains(t, err, "source unreachable")
	assert.Equal(t, c.Held(), 0)

	src.objectErr = nil
	body, _, err := c.At(t.Context(), "shop")
	assert.NilError(t, err)
	assert.Equal(t, body, "one")
	assert.Equal(t, c.Held(), 1)
}

func TestAPointerThatCannotBeResolvedIsTheWholeAnswer(t *testing.T) {
	src := &fakeSource{resolveErr: errors.New("no pointer")}
	c := newCache(t, src)

	_, _, err := c.At(t.Context(), "shop")
	assert.ErrorContains(t, err, "no pointer")
	assert.Equal(t, len(c.Keys()), 0)
}

func TestWhatParseRefusesTheCacheRefuses(t *testing.T) {
	src := &fakeSource{}
	src.put("shop", "one", 1)
	c, err := New[name, string, ref](src, func([]byte) (string, error) { return "", errors.New("unreadable") })
	assert.NilError(t, err)

	_, _, err = c.At(t.Context(), "shop")
	assert.ErrorContains(t, err, "unreadable")
	assert.Equal(t, c.Held(), 0)
}

func TestTheLeastRecentlyUsedIsTheOneDropped(t *testing.T) {
	src := &fakeSource{}
	c := newCache(t, src, WithMax(2))
	src.put("first", "one", 1)
	src.put("second", "two", 1)
	src.put("third", "three", 1)

	for _, at := range []name{"first", "second", "first", "third"} {
		_, _, err := c.At(t.Context(), at)
		assert.NilError(t, err)
	}
	assert.Equal(t, c.Held(), 2)

	_, before := src.counts()
	_, _, err := c.At(t.Context(), "first")
	assert.NilError(t, err)
	_, after := src.counts()
	assert.Equal(t, after, before, "the first was read again, so it was kept")

	_, _, err = c.At(t.Context(), "second")
	assert.NilError(t, err)
	_, after = src.counts()
	assert.Equal(t, after, before+1, "the second was the least recently used, so it was dropped")
}

func TestKeysAreEveryKeyAskedForInOrder(t *testing.T) {
	src := &fakeSource{}
	c := newCache(t, src)
	assert.Equal(t, len(c.Keys()), 0)

	for _, at := range []name{"shop/staging", "books/prod", "shop/prod", "books/prod"} {
		src.put(at, string(at), 1)
		_, _, err := c.At(t.Context(), at)
		assert.NilError(t, err)
	}
	assert.DeepEqual(t, c.Keys(), []name{"books/prod", "shop/prod", "shop/staging"})
}
