package cache_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/services/worker/cache"
)

// asked is the primitives service as the adapter asks it: what it was asked, and
// what it answers.
type asked struct {
	calls []string
	err   error
}

func (a *asked) record(call string, grant invoke.Grant) {
	a.calls = append(a.calls, call+" "+grant.Handle)
}

func (a *asked) CacheGet(_ context.Context, grant invoke.Grant, key string) ([]byte, error) {
	a.record("get "+key, grant)
	return []byte("v"), a.err
}

func (a *asked) CachePut(_ context.Context, grant invoke.Grant, key string, value []byte) error {
	a.record("put "+key+"="+string(value), grant)
	return a.err
}

func (a *asked) CacheDelete(_ context.Context, grant invoke.Grant, key string) error {
	a.record("delete "+key, grant)
	return a.err
}

func (a *asked) CacheList(_ context.Context, grant invoke.Grant, prefix string) ([]string, error) {
	a.record("list "+prefix, grant)
	return []string{"k"}, a.err
}

func TestTheAdapterNeedsSomethingToAsk(t *testing.T) {
	_, err := cache.New(nil)
	require.Error(t, err)
}

// Every call is asked of the primitives service for the grant's cache, and its
// answer comes back as given.
func TestEveryCallIsAskedOfThePrimitivesService(t *testing.T) {
	ctx := t.Context()
	a := &asked{}
	c, err := cache.New(a)
	require.NoError(t, err)
	opened, err := c.Open(ctx, invoke.Grant{Kind: "cache", Handle: "shop/prod/QmA"})
	require.NoError(t, err)
	require.Empty(t, a.calls, "opening asks nothing")

	v, err := opened.Get(ctx, "k")
	require.NoError(t, err)
	require.Equal(t, "v", string(v))
	require.NoError(t, opened.Put(ctx, "k", []byte("v")))
	require.NoError(t, opened.Delete(ctx, "k"))
	keys, err := opened.List(ctx, "")
	require.NoError(t, err)
	require.Equal(t, []string{"k"}, keys)
	require.Equal(t, []string{"get k shop/prod/QmA", "put k=v shop/prod/QmA", "delete k shop/prod/QmA", "list  shop/prod/QmA"}, a.calls)

	a.err = errors.New("no primitives node answered")
	_, err = opened.Get(ctx, "k")
	require.ErrorIs(t, err, a.err)
	require.ErrorIs(t, opened.Put(ctx, "k", nil), a.err)
}
