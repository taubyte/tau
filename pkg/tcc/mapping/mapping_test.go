package mapping_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/tcc/mapping"
	"github.com/taubyte/tau/pkg/tcc/object"
)

func compiled(t *testing.T) object.Object[object.Refrence] {
	t.Helper()
	o := object.New[object.Refrence]()
	o.Set("name", "shop")
	o.Set("limits", map[string]any{"memory": 64, "inner": map[string]any{"cpu": 1}})
	child, err := o.CreatePath("function", "f1")
	require.NoError(t, err)
	child.Set("id", "f1")
	return o
}

func values(s mapping.Source) map[string]any {
	out := map[string]any{}
	for k, v := range s.Values() {
		out[k] = v
	}
	return out
}

func objects(s mapping.Source) map[string]mapping.Source {
	out := map[string]mapping.Source{}
	for k, c := range s.Objects() {
		out[k] = c
	}
	return out
}

func TestANodeHoldsItsMapValuesAsNodes(t *testing.T) {
	s := mapping.Object(compiled(t))

	require.Equal(t, map[string]any{"name": "shop"}, values(s))
	nodes := objects(s)
	require.Len(t, nodes, 2)
	require.Equal(t, map[string]any{"memory": 64}, values(nodes["limits"]))
	require.Contains(t, objects(nodes["limits"]), "inner")
	require.Equal(t, map[string]any{"id": "f1"}, values(objects(nodes["function"])["f1"]))

	require.True(t, mapping.Carries(s, "name"))
	require.True(t, mapping.Carries(s, "limits", "inner", "cpu"))
	require.True(t, mapping.Carries(s, "function", "f1", "id"))
	require.False(t, mapping.Carries(s, "limits", "cpu"))
	require.False(t, mapping.Carries(s, "nowhere", "id"))
	require.False(t, mapping.Carries(s))
}

func TestStoppingAWalkEarlyStops(t *testing.T) {
	s := mapping.Object(compiled(t))
	for range s.Values() {
		break
	}
	n := 0
	for range s.Objects() {
		n++
		break
	}
	require.Equal(t, 1, n)

	limits := objects(s)["limits"]
	for range limits.Values() {
		break
	}
	for range limits.Objects() {
		break
	}

	o := object.New[object.Refrence]()
	o.Set("a", map[string]any{})
	o.Set("b", map[string]any{})
	n = 0
	for range mapping.Object(o).Objects() {
		n++
		break
	}
	require.Equal(t, 1, n)
}

func TestLeafAndBranchRefuseWithWhere(t *testing.T) {
	s := mapping.Object(compiled(t))

	err := mapping.Leaf(s, "object")
	require.ErrorIs(t, err, mapping.ErrUndeclared)
	require.ErrorContains(t, err, "object/")
	require.NoError(t, mapping.Leaf(objects(objects(s)["function"])["f1"], "x"))

	require.ErrorIs(t, mapping.Branch(s, "object"), mapping.ErrUndeclared)
	require.ErrorContains(t, mapping.Branch(s, "object"), "object/name")
	require.NoError(t, mapping.Branch(objects(s)["function"], "x"))

	require.Equal(t, "a/b", mapping.Under("a", "b"))
	require.ErrorContains(t, mapping.Undeclared("a/b"), "a/b")
}

func TestEntriesAreNodes(t *testing.T) {
	got, err := mapping.Entries([]any{map[string]any{"a": "x"}}, "l")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, map[string]any{"a": "x"}, values(got[0]))

	_, err = mapping.Entries("x", "l")
	require.ErrorIs(t, err, mapping.ErrMistyped)
	_, err = mapping.Entries([]any{"x"}, "l")
	require.ErrorIs(t, err, mapping.ErrMistyped)
	require.ErrorContains(t, err, "l/0")
}

func TestScalarsAreReadOrRefused(t *testing.T) {
	strs, err := mapping.Strings([]string{"a"}, "s")
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, strs)
	strs, err = mapping.Strings([]any{"a", "b"}, "s")
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, strs)
	_, err = mapping.Strings([]any{1}, "s")
	require.ErrorIs(t, err, mapping.ErrMistyped)
	_, err = mapping.Strings(1, "s")
	require.ErrorIs(t, err, mapping.ErrMistyped)

	txt, err := mapping.Text("a", "t")
	require.NoError(t, err)
	require.Equal(t, "a", txt)
	_, err = mapping.Text(1, "t")
	require.ErrorIs(t, err, mapping.ErrMistyped)

	b, err := mapping.Bool(true, "b")
	require.NoError(t, err)
	require.True(t, b)
	_, err = mapping.Bool("x", "b")
	require.ErrorIs(t, err, mapping.ErrMistyped)

	for _, v := range []any{int(3), int64(3), int32(3), time.Duration(3), uint64(3), float64(3)} {
		n, err := mapping.Int(v, "i")
		require.NoError(t, err)
		require.EqualValues(t, 3, n)
	}
	for _, v := range []any{uint64(math.MaxUint64), 3.5, "3"} {
		_, err := mapping.Int(v, "i")
		require.ErrorIs(t, err, mapping.ErrMistyped)
	}

	for _, v := range []any{float64(2), int(2), int64(2)} {
		f, err := mapping.Float(v, "f")
		require.NoError(t, err)
		require.InDelta(t, 2.0, f, 0)
	}
	_, err = mapping.Float("2", "f")
	require.ErrorIs(t, err, mapping.ErrMistyped)
}
