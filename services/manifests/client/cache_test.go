package client

import (
	"context"
	"errors"
	"testing"

	"github.com/taubyte/tau/pkg/objectcache"
	"gotest.tools/v3/assert"
)

// fakeRegistry answers a cache's two reads by project and environment.
type fakeRegistry struct {
	pointers map[Deployment]Pointer
	objects  map[ObjectID][]byte
}

func (f *fakeRegistry) Resolve(ctx context.Context, project, environment string) (Pointer, error) {
	p, ok := f.pointers[Deployment{project, environment}]
	if !ok {
		return Pointer{}, errors.New("no such deployment")
	}
	return p, nil
}

func (f *fakeRegistry) Object(ctx context.Context, id ObjectID) ([]byte, error) {
	b, ok := f.objects[id]
	if !ok {
		return nil, errors.New("no such object")
	}
	return b, nil
}

func (f *fakeRegistry) put(at Deployment, body string, revision uint64) {
	if f.pointers == nil {
		f.pointers = map[Deployment]Pointer{}
		f.objects = map[ObjectID][]byte{}
	}
	id := IDOf([]byte(body))
	f.objects[id] = []byte(body)
	f.pointers[at] = Pointer{Object: id, Revision: revision}
}

func asString(b []byte) (string, error) { return string(b), nil }

func TestACacheNeedsARegistryToReadFrom(t *testing.T) {
	_, err := NewCache[string](nil, asString)
	assert.ErrorIs(t, err, objectcache.ErrNoSource)
}

func TestACacheReadsADeploymentByItsProjectAndEnvironment(t *testing.T) {
	reg := &fakeRegistry{}
	c, err := NewCache(reg, asString)
	assert.NilError(t, err)

	for _, at := range []Deployment{{"shop", "staging"}, {"books", "prod"}, {"shop", "prod"}} {
		reg.put(at, at.String(), 1)
		body, pointer, err := c.At(t.Context(), at)
		assert.NilError(t, err)
		assert.Equal(t, body, at.String())
		assert.Equal(t, pointer.Object, IDOf([]byte(at.String())))
	}

	held := c.Keys()
	assert.Equal(t, len(held), 3)
	assert.Equal(t, held[0].String(), "books/prod")
	assert.Equal(t, held[1].String(), "shop/prod")
	assert.Equal(t, held[2].String(), "shop/staging")
}
