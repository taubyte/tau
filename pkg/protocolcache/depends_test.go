package protocolcache

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestASecondReadThatTouchesNothingNewIsWithinTheFirst(t *testing.T) {
	held := Depends{Keys: []string{"h/a", "o/1"}, Prefixes: []string{"m/shop/prod/"}}
	require.True(t, Depends{Keys: []string{"o/1", "m/shop/prod/r/x"}}.Within(held), "a key under a held prefix is held")
	require.True(t, Depends{Prefixes: []string{"m/shop/prod/"}}.Within(held))
	require.False(t, Depends{Keys: []string{"o/2"}}.Within(held))
	require.False(t, Depends{Prefixes: []string{"m/blog/prod/"}}.Within(held))
}

func TestADependsNotesWhatAReadTouchedOnce(t *testing.T) {
	var d Depends
	d.Read("/h/a")
	d.Read("h/a")
	d.Listed("/m/shop/")
	d.Listed("m/shop/")
	require.Equal(t, Depends{Keys: []string{"h/a"}, Prefixes: []string{"m/shop/"}}, d, "a key or prefix noted twice, or with its leading slash")
	require.True(t, d.Covers("/m/shop/r/1"))
	require.Equal(t, Depends{Prefixes: []string{"m/shop/"}}, covered(Depends{Keys: []string{"m/shop/x"}, Prefixes: []string{"m/shop/"}}), "a key its own prefix holds")
	require.Equal(t, Depends{Keys: []string{"h/a", "o/2"}, Prefixes: []string{"m/shop/", "m/blog/"}},
		union(d, Depends{Keys: []string{"o/2", "m/shop/x"}, Prefixes: []string{"m/blog/"}}))
}
