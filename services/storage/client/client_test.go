package client_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/iotest"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	cmclient "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	storage "github.com/taubyte/tau/services/storage/client"
	"github.com/taubyte/tau/services/storage/storagetest"
)

// serving is a storage node and a client on another node that finds it by discovery.
func serving(t *testing.T) (*storage.Client, *servicetest.Instance) {
	t.Helper()
	at, caller := nodes(t)
	return clientOn(t, caller), at
}

// nodes is a storage node and another node that finds it by discovery.
func nodes(t *testing.T) (at, caller *servicetest.Instance) {
	t.Helper()
	mn := peertest.Net(t)
	at = servicetest.New(t, mn)
	at.Start(t, service.CM, cmmock.New(cmclient.Defaults()).On(at.For(t, service.CM)))
	storagetest.Serve(t, at)
	caller = servicetest.New(t, mn, at)
	servicetest.Finds(t, caller, storage.Protocol, at.ID())
	return at, caller
}

func clientOn(t *testing.T, n taupeer.Node) *storage.Client {
	t.Helper()
	c := storage.New(n)
	t.Cleanup(func() { c.Close() })
	return c
}

func address(t *testing.T) storage.Address {
	t.Helper()
	at, err := storage.NewAddress("shop", "prod", "QmBucket", "main")
	require.NoError(t, err)
	return at
}

func read(t *testing.T, s storage.Store, root string) []byte {
	t.Helper()
	r, err := s.Read(t.Context(), root)
	require.NoError(t, err)
	defer r.Close()
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	return got
}

// AN OBJECT PUT THROUGH THE CLIENT IS ITS VERSIONS, ITS LISTING AND ITS BYTES, read
// back from the node discovery found, in more chunks than one message carries.
func TestAPutIsReadBackAsItsVersionsAndBytes(t *testing.T) {
	ctx := t.Context()
	c, at := serving(t)
	a := address(t)
	content := bytes.Repeat([]byte("0123456789"), 60_000)

	put, err := c.Put(ctx, a, "photos/cat.png", storage.Object{
		ContentType: "image/png", Metadata: map[string]string{"owner": "alice"}, Versioned: true, ID: "put-1",
	}, bytes.NewReader(content))
	require.NoError(t, err)
	require.Equal(t, a, put.Address)
	require.Equal(t, "photos/cat.png", put.Name)
	require.EqualValues(t, len(content), put.Record.Size)
	require.Equal(t, "image/png", put.Record.ContentType)
	require.Equal(t, map[string]string{"owner": "alice"}, put.Record.Metadata)
	require.NotEmpty(t, put.Writer)

	held, ok := c.Held()
	require.True(t, ok)
	require.Equal(t, at.ID(), held)

	current, err := c.Current(ctx, a, "photos/cat.png")
	require.NoError(t, err)
	require.Equal(t, put.Record.RootCID, current.Record.RootCID)
	require.Equal(t, content, read(t, c, current.Record.RootCID))

	second, err := c.Put(ctx, a, "photos/cat.png", storage.Object{Versioned: true}, bytes.NewReader([]byte("v2")))
	require.NoError(t, err)
	versions, err := c.Versions(ctx, a, "photos/cat.png", 0)
	require.NoError(t, err)
	require.Len(t, versions, 2)
	require.Equal(t, second.Record.RootCID, versions[0].Record.RootCID, "newest first")

	_, err = c.Put(ctx, a, "notes/todo.txt", storage.Object{}, bytes.NewReader([]byte("milk")))
	require.NoError(t, err)
	listed, err := c.List(ctx, a, "photos/", "", 0)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "photos/cat.png", listed[0].Name)

	size, err := c.Size(ctx, a)
	require.NoError(t, err)
	require.EqualValues(t, len(content)+len("v2")+len("milk"), size)

	gone, err := c.Delete(ctx, a, "notes/todo.txt")
	require.NoError(t, err)
	require.True(t, gone.Tombstone())
	_, err = c.Current(ctx, a, "notes/todo.txt")
	require.ErrorIs(t, err, storage.ErrNotFound)
}

func TestAnEmptyObjectReadsAsNoBytes(t *testing.T) {
	c, _ := serving(t)
	v, err := c.Put(t.Context(), address(t), "empty", storage.Object{}, bytes.NewReader(nil))
	require.NoError(t, err)
	require.Empty(t, read(t, c, v.Record.RootCID))
}

// ONE NODE IS REACHED BY ITS ID, and what it refuses is the refusal at the caller.
func TestOneNodeIsReachedByItsID(t *testing.T) {
	ctx := t.Context()
	c, at := serving(t)
	remote, err := c.At(at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })
	a := address(t)

	v, err := remote.Put(ctx, a, "a", storage.Object{}, bytes.NewReader([]byte("abc")))
	require.NoError(t, err)
	require.Equal(t, []byte("abc"), read(t, remote, v.Record.RootCID))

	_, err = remote.Current(ctx, a, "missing")
	require.ErrorIs(t, err, storage.ErrNotFound)
	_, err = remote.Read(ctx, "not-a-root")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	var none storage.Address
	_, err = remote.Versions(ctx, none, "a", 0)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = remote.List(ctx, none, "", "", 0)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = remote.Delete(ctx, none, "a")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = remote.Size(ctx, none)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = remote.Put(ctx, none, "a", storage.Object{}, bytes.NewReader([]byte("abc")))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestAPutWhoseSourceFailsStoresNothing(t *testing.T) {
	ctx := t.Context()
	c, _ := serving(t)
	a := address(t)
	broken := errors.New("the disk went away")

	_, err := c.Put(ctx, a, "half", storage.Object{}, io.MultiReader(bytes.NewReader([]byte("abc")), iotest.ErrReader(broken)))
	require.ErrorIs(t, err, broken)
	_, err = c.Current(ctx, a, "half")
	require.ErrorIs(t, err, storage.ErrNotFound)
}

func TestAPutItsCallerLeftStoresNothing(t *testing.T) {
	c, at := serving(t)
	remote, err := c.At(at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })
	a := address(t)

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = remote.Put(gone, a, "never", storage.Object{}, bytes.NewReader([]byte("abc")))
	require.Error(t, err)
	_, err = c.Current(t.Context(), a, "never")
	require.ErrorIs(t, err, storage.ErrNotFound)
}

// A PUT WHOSE ANSWER BROKE ON ITS WAY BACK IS ONE VERSION, asked again under its id
// as a workload's bucket asks it: the node stored it, and the one stream its answer
// came on reset after the answer's headers.
func TestAPutWhoseAnswerBrokeOnItsWayBackIsOneVersion(t *testing.T) {
	ctx := t.Context()
	_, caller := nodes(t)
	lossy, answers := rpctest.LoseOn(caller, storage.Protocol)
	c := clientOn(t, lossy)
	a := address(t)

	answers.Next()
	err := rpc.Retry{}.Repeat(ctx, storage.Puts{}, func(ctx context.Context) error {
		_, err := c.Put(ctx, a, "once", storage.Object{ID: "put-1"}, bytes.NewReader([]byte("once")))
		return err
	})
	require.NoError(t, err, "a put whose answer was lost was not asked again")
	require.Equal(t, 1, answers.Lost())
	versions, err := c.Versions(ctx, a, "once", 0)
	require.NoError(t, err)
	require.Len(t, versions, 1, "a put that landed was stored again")
}

// A PUT IS ASKED AGAIN ONLY WHILE ITS OUTCOME IS UNKNOWN: it never reached the
// service, its answer was lost, or fewer nodes took it than the cloud promises.
func TestAPutIsAskedAgainOnlyWhileItsOutcomeIsUnknown(t *testing.T) {
	mn := peertest.Net(t)
	caller := servicetest.New(t, mn)
	silent := servicetest.New(t, mn, caller)
	c := storage.New(caller)
	t.Cleanup(func() { c.Close() })
	remote, err := c.At(silent.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })
	_, err = remote.Current(t.Context(), address(t), "a")
	require.True(t, rpc.Unreached(err), "%v", err)
	require.True(t, storage.Puts{}.Again(err))

	underHeld := connect.NewError(connect.CodeUnavailable, errors.New("one of two took it"))
	underHeld.Meta().Set(storage.UnderHeldMeta, "1")
	require.ErrorIs(t, storage.Unwire(underHeld), storage.ErrUnderHeld)
	require.True(t, storage.Puts{}.Again(storage.Unwire(underHeld)))
	require.True(t, storage.Puts{}.Again(connect.NewError(connect.CodeUnavailable, errors.New("lost"))))

	require.False(t, storage.Puts{}.Again(connect.NewError(connect.CodeInvalidArgument, errors.New("no"))))
	require.False(t, storage.Puts{}.Again(errors.New("a failure nothing named")))

	refused := errors.New("refused")
	require.Equal(t, refused, storage.Unwire(refused))
	require.ErrorIs(t, storage.Unwire(connect.NewError(connect.CodeNotFound, refused)), storage.ErrNotFound)
}

func TestAnAddressIsBuiltOnlyFromEverySegment(t *testing.T) {
	_, err := storage.NewBucket("shop", "", "QmBucket")
	require.ErrorIs(t, err, storage.ErrEmptyIdentity)
	_, err = storage.NewAddress("", "prod", "QmBucket", "main")
	require.ErrorIs(t, err, storage.ErrEmptyIdentity)

	var bucket storage.Bucket
	require.False(t, bucket.Valid())
	_, err = bucket.Instance("main")
	require.ErrorIs(t, err, storage.ErrNoAddress)

	b, err := storage.NewBucket("shop", "prod", "QmBucket")
	require.NoError(t, err)
	require.True(t, b.Valid())
	_, err = b.Instance("")
	require.ErrorIs(t, err, storage.ErrEmptyIdentity)

	a, err := b.Instance("main")
	require.NoError(t, err)
	require.True(t, a.Valid())
	require.Equal(t, "main", a.Instance())
	require.Equal(t, b, a.Bucket())
	require.Equal(t, "shop", b.Project())
	require.Equal(t, "prod", b.Environment())
	require.Equal(t, "QmBucket", b.Name())
	require.Equal(t, "shop/prod/QmBucket/main", a.String())
	require.Equal(t, "storage:<no address>", storage.Address{}.String())

	back, err := storage.AddressOf(storage.WireAddress(a))
	require.NoError(t, err)
	require.Equal(t, a, back)
}

func TestAVersionIsItsAddressNameAndWriter(t *testing.T) {
	a := address(t)
	rec := storage.VersionRecord{RootCID: "bafy", Size: 3, Writer: "QmWriter", Metadata: map[string]string{}}

	_, err := storage.NewVersion(storage.Address{}, "a", 1, rec)
	require.ErrorIs(t, err, storage.ErrNoAddress)
	_, err = storage.NewVersion(a, "", 1, rec)
	require.ErrorIs(t, err, storage.ErrEmptyObjectName)
	_, err = storage.NewVersion(a, "a", 1, storage.VersionRecord{})
	require.ErrorIs(t, err, storage.ErrEmptyIdentity)

	v, err := storage.NewVersion(a, "a", 7, rec)
	require.NoError(t, err)
	require.Nil(t, v.Record.Metadata, "no metadata is none, however it was spelled")
	require.Equal(t, "QmWriter", v.Writer)
	require.NotEmpty(t, v.WriterSegment)
	require.False(t, v.Tombstone())

	back, err := storage.VersionFromWire(a, "a", storage.WireVersion(v))
	require.NoError(t, err)
	require.Equal(t, v, back)
}
