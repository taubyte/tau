package volume_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	storage "github.com/taubyte/tau/services/storage/client"
	"github.com/taubyte/tau/services/worker/volume"
)

// versioned is a storage service holding what was put, by root, and each name's
// current version.
type versioned struct {
	at      storage.Address
	name    string
	object  storage.Object
	held    map[string]string
	current map[string]storage.Version
	fail    error
}

func (v *versioned) Put(_ context.Context, at storage.Address, name string, o storage.Object, content io.Reader) (storage.Version, error) {
	body, err := io.ReadAll(content)
	if err != nil {
		return storage.Version{}, err
	}
	if v.fail != nil {
		return storage.Version{}, v.fail
	}
	v.at, v.name, v.object = at, name, o
	root := "bafy" + string(body)
	v.held[root] = string(body)
	out := storage.Version{Name: name, Record: storage.VersionRecord{RootCID: root, Metadata: o.Metadata}}
	if v.current == nil {
		v.current = map[string]storage.Version{}
	}
	v.current[at.String()+"/"+name] = out
	return out, nil
}

func (v *versioned) Read(_ context.Context, root string) (io.ReadCloser, error) {
	body, ok := v.held[root]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(strings.NewReader(body)), nil
}

func (v *versioned) Current(_ context.Context, at storage.Address, name string) (storage.Version, error) {
	if v.fail != nil {
		return storage.Version{}, v.fail
	}
	out, ok := v.current[at.String()+"/"+name]
	if !ok {
		return storage.Version{}, storage.ErrNotFound
	}
	return out, nil
}
func (*versioned) Versions(context.Context, storage.Address, string, int) ([]storage.Version, error) {
	return nil, errors.New("unused")
}
func (*versioned) List(context.Context, storage.Address, string, string, int) ([]storage.Version, error) {
	return nil, errors.New("unused")
}
func (*versioned) Delete(context.Context, storage.Address, string) (storage.Version, error) {
	return storage.Version{}, errors.New("unused")
}
func (*versioned) Size(context.Context, storage.Address) (uint64, error) {
	return 0, errors.New("unused")
}

func TestACheckpointIsAVersionInTheVolumesOwnBucket(t *testing.T) {
	ctx := t.Context()
	store := &versioned{held: map[string]string{}}
	c := volume.Checkpoints(store)

	id, err := c.Put(ctx, "shop/prod/QmData", strings.NewReader("tar"))
	require.NoError(t, err)
	want, err := storage.NewAddress("shop", "prod", "QmData", "checkpoints")
	require.NoError(t, err)
	require.Equal(t, want, store.at)
	require.Equal(t, "checkpoint", store.name, "every checkpoint a version of one name")
	require.Equal(t, "application/x-tar", store.object.ContentType)

	r, err := c.Read(ctx, id)
	require.NoError(t, err)
	body, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, "tar", string(body))

	_, err = c.Put(ctx, "no-handle", strings.NewReader("tar"))
	require.Error(t, err, "a handle that names no volume")
}

// The pointer is an object of its own beside the checkpoints, its metadata naming
// the one a restore reads. The names are spelled out here rather than read off the
// package: every node in a cloud reads the pointer another wrote.
func TestThePointerIsAnObjectBesideTheCheckpoints(t *testing.T) {
	ctx := t.Context()
	store := &versioned{held: map[string]string{}}
	c := volume.Checkpoints(store)

	_, found, err := c.Recorded(ctx, "shop/prod/QmData")
	require.NoError(t, err)
	require.False(t, found, "a volume never checkpointed")

	require.NoError(t, c.Record(ctx, "shop/prod/QmData", "bafyone"))
	want, err := storage.NewAddress("shop", "prod", "QmData", "checkpoints")
	require.NoError(t, err)
	require.Equal(t, want, store.at)
	require.Equal(t, "pointer", store.name)
	require.Equal(t, map[string]string{"checkpoint": "bafyone"}, store.object.Metadata)
	id, found, err := c.Recorded(ctx, "shop/prod/QmData")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "bafyone", id)

	store.current[want.String()+"/pointer"] = storage.Version{Record: storage.VersionRecord{Tombstone: true}}
	_, found, err = c.Recorded(ctx, "shop/prod/QmData")
	require.NoError(t, err)
	require.False(t, found, "a deleted pointer")

	_, _, err = c.Recorded(ctx, "no-handle")
	require.Error(t, err)
	require.Error(t, c.Record(ctx, "no-handle", "bafyone"))

	store.fail = errors.New("no storage node answered")
	_, _, err = c.Recorded(ctx, "shop/prod/QmData")
	require.ErrorIs(t, err, store.fail)
	require.ErrorIs(t, c.Record(ctx, "shop/prod/QmData", "bafytwo"), store.fail)
}
