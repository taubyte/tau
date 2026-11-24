package specs_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	projectv1 "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/mapping"
	"github.com/taubyte/tau/pkg/tcc/object"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// compiledCorpus is every corpus project, compiled.
func compiledCorpus(t testing.TB) map[string]object.Object[object.Refrence] {
	t.Helper()
	root := filepath.Join("..", "..", "instance", "dream", "projects", "with")
	out := map[string]object.Object[object.Refrence]{}
	require.NoError(t, filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.Name() != "project.yaml" {
			return err
		}
		dir := filepath.Dir(p)
		c, err := schema.New(schema.WithLocal(dir), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject))
		require.NoError(t, err)
		obj, _, err := c.Compile(context.Background())
		require.NoError(t, err, dir)
		rel, err := filepath.Rel(root, dir)
		require.NoError(t, err)
		out[rel] = obj
		return nil
	}))
	require.NotEmpty(t, out)
	return out
}

// Every value of every corpus project lands in a declared field: the mapper refuses
// anything else, so mapping one is the proof.
func TestEveryCorpusProjectMapsOntoItsMessage(t *testing.T) {
	for name, obj := range compiledCorpus(t) {
		c, err := specs.Map(obj)
		require.NoError(t, err, name)
		require.Equal(t, schema.UnissuedProject, c.GetObject().GetId(), name)

		b, err := c.MarshalVT()
		require.NoError(t, err)
		var back projectv1.Compiled
		require.NoError(t, back.UnmarshalVT(b))
		require.True(t, proto.Equal(c, &back), name)
	}
}

func TestAnUndeclaredKeyIsRefusedWithWhere(t *testing.T) {
	for _, obj := range compiledCorpus(t) {
		root, err := obj.Child("object").Object()
		require.NoError(t, err)
		root.Set("nonsense", "x")
		_, err = specs.Map(obj)
		require.ErrorIs(t, err, mapping.ErrUndeclared)
		require.ErrorContains(t, err, "object/nonsense")
		return
	}
}

func TestAValueOfTheWrongTypeIsRefused(t *testing.T) {
	for _, obj := range compiledCorpus(t) {
		root, err := obj.Child("object").Object()
		require.NoError(t, err)
		root.Set("name", 7)
		_, err = specs.Map(obj)
		require.ErrorIs(t, err, mapping.ErrMistyped)
		return
	}
}

// A lowered container keeps what it became beside what it reaches, under one key:
// the engine merges the two declarations. An entry with ops is a grant, and the
// rest are the resources it lowered into.
func TestALoweredContainerKeepsItsResourcesApartFromItsGrants(t *testing.T) {
	c, err := specs.Map(compiledCorpus(t)["workflow"])
	require.NoError(t, err)
	require.Len(t, c.GetObject().GetWorkflow(), 1)
	for _, wf := range c.GetObject().GetWorkflow() {
		require.Empty(t, wf.GetFunction(), "the workflow reaches no function itself")
		require.Len(t, wf.GetFunctionHeld(), 3, "one function per step")
		require.NotEmpty(t, wf.GetSyncHeld())
		grants := 0
		for _, fn := range wf.GetFunctionHeld() {
			for label, g := range fn.GetFunction() {
				require.NotEmpty(t, g.GetOps(), label)
				grants++
			}
		}
		require.Equal(t, 2, grants, "reserve and charge each call a function")
	}
}

// alien is a value no declared field holds.
type alien int

// mapRefuses says mapping obj fails as the schema refusing what it met.
func mapRefuses(t *testing.T, obj object.Object[object.Refrence], at string) {
	t.Helper()
	_, err := specs.Map(obj)
	require.Error(t, err, at)
	require.True(t, errors.Is(err, mapping.ErrUndeclared) || errors.Is(err, mapping.ErrMistyped), "%s: %v", at, err)
}

// refusesInside walks what a value holds: a map, or a list of entries.
func refusesInside(t *testing.T, obj object.Object[object.Refrence], v any, at string) {
	switch x := v.(type) {
	case map[string]any:
		refusesEverywhere(t, obj, x, at)
	case []any:
		for i, e := range x {
			if em, ok := e.(map[string]any); ok {
				refusesEverywhere(t, obj, em, fmt.Sprintf("%s/%d", at, i))
			}
		}
	}
}

// refusesEverywhere puts an undeclared key in m and a value of no declared type in
// place of each of its values, mapping obj each time.
func refusesEverywhere(t *testing.T, obj object.Object[object.Refrence], m map[string]any, at string) {
	m["zz_undeclared"] = "x"
	mapRefuses(t, obj, at)
	delete(m, "zz_undeclared")
	for _, k := range slices.Sorted(maps.Keys(m)) {
		v := m[k]
		refusesInside(t, obj, v, at+"/"+k)
		m[k] = alien(0)
		mapRefuses(t, obj, at+"/"+k)
		m[k] = v
	}
}

// refusesEverywhereIn is refusesEverywhere for a node of the compiled object and
// every node under it.
func refusesEverywhereIn(t *testing.T, obj, o object.Object[object.Refrence], at string) {
	o.Set("zz_undeclared", "x")
	mapRefuses(t, obj, at)
	o.DeleteValue("zz_undeclared")
	values := map[string]any{}
	for k, v := range o.Values() {
		values[k] = v
	}
	for _, k := range slices.Sorted(maps.Keys(values)) {
		v := values[k]
		refusesInside(t, obj, v, at+"/"+k)
		o.Set(k, alien(0))
		mapRefuses(t, obj, at+"/"+k)
		o.Set(k, v)
	}
	for k, c := range o.Objects() {
		refusesEverywhereIn(t, obj, c, at+"/"+k)
	}
}

// The mapper checks every key it meets: a key the schema does not declare, or a
// value not of its declared type, anywhere in any corpus project, is refused.
func TestEveryKeyOfEveryCorpusProjectIsChecked(t *testing.T) {
	for name, obj := range compiledCorpus(t) {
		refusesEverywhereIn(t, obj, obj, name)
		_, err := specs.Map(obj)
		require.NoError(t, err, name)
	}
}
