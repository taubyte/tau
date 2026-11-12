package secrets

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// versions is a vault holding each name's versions, oldest first, and counting
// its reads.
type versions struct {
	held map[string][]string
	gets int
	fail error
	prev error
}

func (v *versions) Get(_ context.Context, name string) ([]byte, error) {
	v.gets++
	if v.fail != nil {
		return nil, v.fail
	}
	vs := v.held[name]
	if len(vs) == 0 {
		return nil, ErrNotSet
	}
	return []byte(vs[len(vs)-1]), nil
}

func (v *versions) Previous(_ context.Context, name string) ([]byte, time.Time, error) {
	if v.prev != nil {
		return nil, time.Time{}, v.prev
	}
	vs := v.held[name]
	if len(vs) < 2 {
		return nil, time.Time{}, ErrNotSet
	}
	return []byte(vs[len(vs)-2]), time.Time{}, nil
}

// named is a key whose id is what comes before its ":", and which refuses a
// value with none.
type named struct{}

func (named) Parse(raw []byte) (string, string, error) {
	id, _, ok := strings.Cut(string(raw), ":")
	if !ok {
		return "", "", errors.New("no id")
	}
	return string(raw), id, nil
}

type stopped struct{ now time.Time }

func (s *stopped) Now() time.Time { return s.now }

func rotating(vs ...string) (*Rotating[string], *versions, *stopped) {
	v := &versions{held: map[string][]string{"k": vs}}
	c := &stopped{now: time.Unix(1_800_000_000, 0)}
	return NewRotating[string](v, "k", named{}, c), v, c
}

// Nothing is held before the vault has the key, and nothing is minted.
func TestAKeyTheVaultLacksIsAnError(t *testing.T) {
	r, _, _ := rotating()
	_, _, err := r.Current(t.Context())
	require.ErrorIs(t, err, ErrNotSet)
	_, err = r.Named(t.Context(), "a")
	require.ErrorIs(t, err, ErrNotSet)
}

// The newest version is taken up Reread after the last read, and the one it
// replaced is still found by its id.
func TestANewVersionIsTakenUpAfterAReread(t *testing.T) {
	ctx := t.Context()
	r, v, c := rotating("a:1")
	id, key, err := r.Current(ctx)
	require.NoError(t, err)
	require.Equal(t, "a", id)
	require.Equal(t, "a:1", key)

	v.held["k"] = append(v.held["k"], "b:2")
	id, _, err = r.Current(ctx)
	require.NoError(t, err)
	require.Equal(t, "a", id, "read again before Reread")

	c.now = c.now.Add(Reread)
	id, _, err = r.Current(ctx)
	require.NoError(t, err)
	require.Equal(t, "b", id)
	key, err = r.Named(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, "a:1", key)
	all, err := r.All(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"b:2", "a:1"}, all)

	// Changed twice, the first is gone.
	v.held["k"] = append(v.held["k"], "c:3")
	c.now = c.now.Add(Reread)
	_, err = r.Named(ctx, "a")
	require.ErrorIs(t, err, ErrUnknownVersion)
}

// An id not held reads the vault again, but at most once per Missed: an id
// anyone may send does not make every request a vault read.
func TestAnUnknownIDReadsTheVaultAtMostOncePerMissed(t *testing.T) {
	ctx := t.Context()
	r, v, c := rotating("a:1")
	_, _, err := r.Current(ctx)
	require.NoError(t, err)
	gets := v.gets

	for _, id := range []string{"x", "y"} {
		_, err = r.Named(ctx, id)
		require.ErrorIs(t, err, ErrUnknownVersion)
	}
	require.Equal(t, gets, v.gets, "an unknown id read the vault within Missed of the last read")

	c.now = c.now.Add(Missed)
	_, err = r.Named(ctx, "x")
	require.ErrorIs(t, err, ErrUnknownVersion)
	require.Equal(t, gets+1, v.gets)

	// A version written since is found by that read.
	v.held["k"] = append(v.held["k"], "b:2")
	c.now = c.now.Add(Missed)
	key, err := r.Named(ctx, "b")
	require.NoError(t, err)
	require.Equal(t, "b:2", key)
}

// A vault that stops answering leaves the version held in use, and an id not
// held is then the vault's error.
func TestAVersionHeldOutlivesAnUnansweringVault(t *testing.T) {
	ctx := t.Context()
	r, v, c := rotating("a:1")
	_, _, err := r.Current(ctx)
	require.NoError(t, err)

	v.fail = errors.New("no member answers")
	c.now = c.now.Add(Reread)
	id, _, err := r.Current(ctx)
	require.NoError(t, err)
	require.Equal(t, "a", id)
	_, err = r.All(ctx)
	require.NoError(t, err)
	c.now = c.now.Add(Missed)
	_, err = r.Named(ctx, "x")
	require.ErrorIs(t, err, v.fail)
}

// A previous version the vault cannot read fails the read, so a reader keeps
// what it held rather than forgetting the version before.
func TestAnUnreadablePreviousVersionFailsTheRead(t *testing.T) {
	r, v, _ := rotating("a:1", "b:2")
	v.prev = errors.New("partials time out")
	_, _, err := r.Current(t.Context())
	require.ErrorIs(t, err, v.prev)
	require.ErrorContains(t, err, "previous k")
	_, err = r.All(t.Context())
	require.ErrorIs(t, err, v.prev)
}

// A version the same as the one it replaced is held once, and a previous one
// that does not parse is not held.
func TestOnlyADistinctParsedPreviousVersionIsHeld(t *testing.T) {
	for name, vs := range map[string][]string{
		"rewritten":   {"a:1", "a:1"},
		"unparseable": {"garbled", "a:1"},
		"one version": {"a:1"},
	} {
		r, _, _ := rotating(vs...)
		all, err := r.All(t.Context())
		require.NoError(t, err, name)
		require.Equal(t, []string{"a:1"}, all, name)
	}
}

// A newest version that does not parse is refused, naming the key.
func TestANewestVersionThatDoesNotParseIsRefused(t *testing.T) {
	r, _, _ := rotating("garbled")
	_, _, err := r.Current(t.Context())
	require.ErrorContains(t, err, "k: no id")
}
