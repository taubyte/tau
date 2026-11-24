package gen

import (
	"fmt"
	"reflect"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

var testWire = Wire{Package: "test.v1", GoImport: "example.com/test/v1", MapperPackage: "test"}

func wireRoot(attrs []*engine.Attribute, children ...*engine.Node) *engine.Node {
	extra := []any{engine.Resource("thing", "Thing", "Thing", "thing")}
	if len(children) > 0 {
		extra = append(extra, engine.Nested(children...))
	}
	return engine.Root(nil,
		engine.DefineGroup("thing", engine.DefineIter(
			append([]*engine.Attribute{engine.String("id", engine.Required())}, attrs...),
			extra...,
		)),
	).With(engine.Identity("id", "name"))
}

func numbersOf(t *testing.T, proto []byte, message string) map[string]string {
	t.Helper()
	body := regexp.MustCompile(`(?s)message ` + message + ` \{\n(.*?)\}`).FindSubmatch(proto)
	require.NotNil(t, body, "no message %s in\n%s", message, proto)
	out := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+) = (\d+);`).FindAllSubmatch(body[1], -1) {
		out[string(m[1])] = string(m[2])
	}
	return out
}

func panicOf(f func()) (msg string) {
	defer func() { msg = fmt.Sprint(recover()) }()
	f()
	return ""
}

func TestAKeyAddedToTheSchemaRenumbersNothingElse(t *testing.T) {
	before, err := RenderProto(wireRoot([]*engine.Attribute{engine.String("call"), engine.String("memory")}), testWire)
	require.NoError(t, err)
	after, err := RenderProto(wireRoot([]*engine.Attribute{engine.String("a"), engine.String("call"), engine.String("memory")}), testWire)
	require.NoError(t, err)

	was, is := numbersOf(t, before, "Thing"), numbersOf(t, after, "Thing")
	require.Len(t, is, len(was)+1)
	for name, n := range was {
		require.Equal(t, n, is[name], "%s moved", name)
	}
	require.NotContains(t, is, "", "every field has a number")
}

func TestTwoFieldsHashingToOneNumberStopTheGenerator(t *testing.T) {
	require.Equal(t, fieldNumber("k92469"), fieldNumber("k155286"))
	_, err := RenderProto(wireRoot([]*engine.Attribute{engine.String("k92469"), engine.String("k155286")}), testWire)
	require.ErrorContains(t, err, "Thing's fields k155286 and k92469 hash to one field number")
}

func TestAFieldNumberIsNeverOneProtoReserves(t *testing.T) {
	for _, name := range []string{"a", "call", "memory", "object", "values"} {
		n := fieldNumber(name)
		require.True(t, n >= 1 && n < 1<<29 && (n < 19000 || n > 19999), "%s is %d", name, n)
	}
}

func TestAKeyDeclaredAsAGroupAndAValueIsRefused(t *testing.T) {
	root := wireRoot([]*engine.Attribute{engine.String("cache")},
		engine.DefineGroup("cache", engine.DefineIter([]*engine.Attribute{engine.String("ttl")})))
	_, err := RenderProto(root, testWire)
	require.ErrorContains(t, err, `thing: "cache" is a group and a value or block`)
	_, err = RenderMapper(root, testWire)
	require.ErrorContains(t, err, "declares one key two ways")
}

func scalar(key ...string) member { return member{key: key, loc: &Located{Key: key, Read: "String"}} }

func TestTwoKeysOneFieldNameStopTheGenerator(t *testing.T) {
	w := &wireTypes{holds: map[*typeDef][]string{}}
	td := &typeDef{name: "K", role: "kind", members: []member{scalar("a-b"), scalar("a_b")}}
	require.Equal(t, "tcc-gen: K has two fields named a_b", panicOf(func() { w.fields(td) }))
}

func TestAKeyUnderAValueStopsTheGenerator(t *testing.T) {
	w := &wireTypes{holds: map[*typeDef][]string{}}
	under := &typeDef{name: "K", role: "kind", members: []member{scalar("x"), scalar("x", "y")}}
	require.Equal(t, "tcc-gen: K's key x/y sits under a value", panicOf(func() { w.trieOf(under) }))

	over := &typeDef{name: "K", role: "kind", members: []member{scalar("x", "y"), scalar("x")}}
	require.Equal(t, "tcc-gen: K's key x is both a value and a node", panicOf(func() { w.trieOf(over) }))
}

// sharing is a kind holding resources of kind k at the key its own entries sit at.
func sharing(entry []member) (*wireTypes, *typeDef) {
	held := &typeDef{name: "Held", role: "kind", key: "k", members: []member{scalar("name")}}
	td := &typeDef{name: "K", role: "kind", members: []member{{key: []string{"k"}, sub: &typeDef{name: "KEntry", role: "entry", members: entry}}}}
	return &wireTypes{holds: map[*typeDef][]string{td: {"k"}}, kind: map[string]*typeDef{"k": held}}, td
}

func required(key string) member {
	return member{key: []string{key}, loc: &Located{Key: []string{key}, Read: "String", Required: true}}
}

func TestEntriesAndResourcesAtOneKeyAreToldApartByWhatOnlyEntriesRequire(t *testing.T) {
	w, td := sharing([]member{required("name"), required("by")})
	root, _ := w.trieOf(td)
	require.Equal(t, []string{"by"}, root.kids["k"].f.by)
	require.Equal(t, "k_held", root.kids["k"].f.shared.name)

	w, td = sharing([]member{required("name")})
	require.Equal(t, "tcc-gen: K's key k holds k resources and entries, and no field the entries require is one the kind lacks, so nothing tells them apart",
		panicOf(func() { w.trieOf(td) }))
}

func TestARecordWithoutAWireFormStopsTheGenerator(t *testing.T) {
	type keyless struct{ X string }
	require.Equal(t, "tcc-gen: record field string.X has no key",
		panicOf(func() { jsonKey(reflect.TypeOf(keyless{}).Field(0)) }))

	w := &wireTypes{pkg: "test.v1"}
	require.Equal(t, "tcc-gen: a record holds int, which has no wire form",
		panicOf(func() { w.recordProto(reflect.TypeOf(0)) }))
}
