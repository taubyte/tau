package watch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestABindingFiresOnceOnEverySessionHoldingIt(t *testing.T) {
	w := New[string](2)
	a, err := w.Open()
	require.NoError(t, err)
	b, err := w.Open()
	require.NoError(t, err)
	require.NotEqual(t, a.ID, b.ID)

	require.True(t, w.Bind(a.ID, "x"))
	require.True(t, w.Bind(b.ID, "x"))
	require.True(t, w.Bind(a.ID, "y"))
	assert.ElementsMatch(t, []string{"x", "y"}, w.Bound())

	w.Fire("x")
	for _, s := range []*Session[string]{a, b} {
		select {
		case <-s.Wake():
		default:
			t.Fatal("a session holding what changed was not woken")
		}
		assert.Equal(t, []string{"x"}, s.Take())
		assert.Empty(t, s.Take(), "what was told is told once")
	}
	w.Fire("x")
	assert.Empty(t, a.Take(), "a binding fired twice")
	w.Fire("unbound")
	assert.Equal(t, []string{"y"}, w.Bound())
}

func TestASessionHoldsABoundedNumberAndClosingReleasesIt(t *testing.T) {
	w := New[string](2)
	s, err := w.Open()
	require.NoError(t, err)
	assert.False(t, w.Bind("no-such-session", "x"))
	require.True(t, w.Bind(s.ID, "x"))
	require.True(t, w.Bind(s.ID, "y"))
	assert.False(t, w.Bind(s.ID, "z"), "a session held more than it may")
	assert.True(t, w.Bind(s.ID, "x"), "binding what it holds again is no more")

	w.Close(s)
	assert.Empty(t, w.Bound(), "a closed session left bindings")
	assert.False(t, w.Bind(s.ID, "x"), "a closed session took a binding")
}
