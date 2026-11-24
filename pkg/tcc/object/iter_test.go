package object

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValuesAndObjectsWalkWhatIsSet(t *testing.T) {
	o := New[Refrence]()
	o.Set("a", 1)
	o.Set("b", 2)
	_, err := o.CreatePath("x")
	require.NoError(t, err)
	_, err = o.CreatePath("y")
	require.NoError(t, err)

	values := map[string]Refrence{}
	for k, v := range o.Values() {
		values[k] = v
	}
	require.Equal(t, map[string]Refrence{"a": 1, "b": 2}, values)

	var names []string
	for k := range o.Objects() {
		names = append(names, k)
	}
	require.ElementsMatch(t, []string{"x", "y"}, names)

	n := 0
	for range o.Values() {
		n++
		break
	}
	for range o.Objects() {
		n++
		break
	}
	require.Equal(t, 2, n)
}
