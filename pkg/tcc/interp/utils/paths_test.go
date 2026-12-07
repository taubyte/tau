package utils

import (
	"context"
	"testing"

	"github.com/taubyte/tau/pkg/tcc/object"
	"github.com/taubyte/tau/pkg/tcc/transform"
	"gotest.tools/v3/assert"
)

func TestIndexById_IndexesResource(t *testing.T) {
	root := object.New[object.Refrence]()
	root.Set("name", "root")

	obj := object.New[object.Refrence]()
	obj.Set("name", "project")

	ctx := transform.NewContext[object.Refrence](context.Background(), root)
	ctx = ctx.Fork(obj)

	err := IndexById(ctx, "functions", "myFunction", "func-id-123", "name")

	assert.NilError(t, err)

	indexPath := "project/functions/myFunction"
	assert.Assert(t, ctx.Store().String(indexPath).Exist())
	assert.Equal(t, ctx.Store().String(indexPath).Get(), "func-id-123")
}

func scoped(t *testing.T, names ...string) transform.Context[object.Refrence] {
	t.Helper()
	root := object.New[object.Refrence]()
	root.Set("name", "root")
	ctx := transform.NewContext[object.Refrence](context.Background(), root)
	for _, n := range names {
		ctx = ctx.Fork(named(n))
	}
	return ctx
}

func named(n string) object.Object[object.Refrence] {
	o := object.New[object.Refrence]()
	o.Set("name", n)
	return o
}

func TestScopeName(t *testing.T) {
	got, err := ScopeName(scoped(t), "name")
	assert.NilError(t, err)
	assert.Equal(t, got, "")
	got, err = ScopeName(scoped(t, "shop", "eu"), "name")
	assert.NilError(t, err)
	assert.Equal(t, got, "shop/eu")
	_, err = ScopeName(transform.NewContext[object.Refrence](context.Background()), "name")
	assert.ErrorContains(t, err, "context path is empty")
	_, err = ScopeName(scoped(t, "shop"), "title")
	assert.ErrorContains(t, err, "path contains no name")
}

func TestResolveNameLooksInOneScopeOnly(t *testing.T) {
	root := scoped(t)
	shop := root.Fork(named("shop"))
	eu := shop.Fork(named("eu"))
	assert.NilError(t, IndexById(root, "db", "orders", "d1", "name"))
	assert.NilError(t, IndexById(shop, "db", "local", "d2", "name"))
	assert.NilError(t, IndexById(eu, "db", "near", "d3", "name"))
	store := root.Store()

	for _, c := range [][3]string{{"", "orders", "d1"}, {"shop", "local", "d2"}, {"shop/eu", "near", "d3"}} {
		id, err := ResolveName(store, c[0], "db", c[1])
		assert.NilError(t, err)
		assert.Equal(t, id, c[2])
	}
	_, err := ResolveName(store, "shop/eu", "db", "local")
	assert.ErrorContains(t, err, `no db named "local" in /shop/eu`)
	_, err = ResolveName(store, "shop", "db", "orders")
	assert.ErrorContains(t, err, `no db named "orders" in /shop`)
	_, err = ResolveName(store, "", "db", "local")
	assert.ErrorContains(t, err, `no db named "local" in the project root`)
}

func TestIndexById_EmptyContextPath(t *testing.T) {
	ctx := transform.NewContext[object.Refrence](context.Background())

	err := IndexById(ctx, "functions", "myFunction", "func-id-123", "name")

	assert.ErrorContains(t, err, "context path is empty")
}

func TestIndexById_InvalidPathType(t *testing.T) {
	root := object.New[object.Refrence]()
	root.Set("name", "root")

	ctx := transform.NewContext[object.Refrence](context.Background(), root, "invalid-type")

	err := IndexById(ctx, "functions", "myFunction", "func-id-123", "name")

	assert.ErrorContains(t, err, "path contains invalid type")
}

func TestIndexById_ObjectWithoutName(t *testing.T) {
	root := object.New[object.Refrence]()
	root.Set("name", "root")

	obj := object.New[object.Refrence]()

	ctx := transform.NewContext[object.Refrence](context.Background(), root)
	ctx = ctx.Fork(obj)

	err := IndexById(ctx, "functions", "myFunction", "func-id-123", "name")

	assert.ErrorContains(t, err, "path contains no name")
}
