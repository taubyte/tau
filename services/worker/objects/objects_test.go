package objects_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/specs"
	cmclient "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	storage "github.com/taubyte/tau/services/storage/client"
	"github.com/taubyte/tau/services/storage/storagetest"
	"github.com/taubyte/tau/services/worker/objects"
)

// served is the storage service on a node of its own, as its client reaches it from
// another, with a failure each call can be made to answer.
type served struct {
	storage.Store

	mu                                sync.Mutex
	putErr, readErr, listErr, current error
	// put is every object a put stored.
	put []storage.Object
	// lost is how many more answers to a put that landed the caller never hears.
	lost int
}

func (s *served) lose(answers int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lost = answers
}

// answered is what the caller hears of a put that answered v and err.
func (s *served) answered(v storage.Version, err error) (storage.Version, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || s.lost == 0 {
		return v, err
	}
	s.lost--
	return storage.Version{}, connect.NewError(connect.CodeUnavailable, errors.New("served: the answer was lost on its way back"))
}

func (s *served) fail(put, read, list, current error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putErr, s.readErr, s.listErr, s.current = put, read, list, current
}

func (s *served) failing() (put, read, list, current error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putErr, s.readErr, s.listErr, s.current
}

func (s *served) Put(ctx context.Context, at storage.Address, name string, o storage.Object, content io.Reader) (storage.Version, error) {
	if err, _, _, _ := s.failing(); err != nil {
		return storage.Version{}, err
	}
	v, err := s.Store.Put(ctx, at, name, o, content)
	if err == nil {
		s.mu.Lock()
		s.put = append(s.put, o)
		s.mu.Unlock()
	}
	return s.answered(v, err)
}

func (s *served) Read(ctx context.Context, root string) (io.ReadCloser, error) {
	if _, err, _, _ := s.failing(); err != nil {
		return nil, err
	}
	return s.Store.Read(ctx, root)
}

func (s *served) List(ctx context.Context, at storage.Address, prefix, after string, limit int) ([]storage.Version, error) {
	if _, _, err, _ := s.failing(); err != nil {
		return nil, err
	}
	return s.Store.List(ctx, at, prefix, after, limit)
}

// Size fails as List does: both read every row of the bucket.
func (s *served) Size(ctx context.Context, at storage.Address) (uint64, error) {
	if _, _, err, _ := s.failing(); err != nil {
		return 0, err
	}
	return s.Store.Size(ctx, at)
}

func (s *served) Current(ctx context.Context, at storage.Address, name string) (storage.Version, error) {
	if _, _, _, err := s.failing(); err != nil {
		return storage.Version{}, err
	}
	return s.Store.Current(ctx, at, name)
}

// reachFor is how long the caller's clients wait for the storage service, as a
// node's own budget does: past the longest cut a fault profile makes and the
// interval discovery doubts a node whose connection was lost, so a partition that
// heals is waited out rather than answered as no node known.
const reachFor = 3 * time.Second

func serving(t *testing.T, mn *peer.Mocknet) *served {
	t.Helper()
	at := servicetest.New(t, mn)
	at.Start(t, service.CM, cmmock.New(cmclient.Defaults()).On(at.For(t, service.CM)))
	storagetest.Serve(t, at)
	caller := servicetest.New(t, mn, at)
	rpc.SetRetry(caller.Node, rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: reachFor})
	servicetest.Finds(t, caller, storage.Protocol, at.ID())
	c := storage.New(caller)
	t.Cleanup(func() { c.Close() })
	return &served{Store: c}
}

// bucketGrant is what services/worker hands the tier for one `storage:` entry.
func bucketGrant(handle string, size int64) invoke.Grant {
	settings := map[string]string{"type": "object"}
	if size > 0 {
		settings["size"] = strconv.FormatInt(size, 10)
	}
	return invoke.Grant{
		Kind: "storage", Label: "receipts", Handle: handle,
		Ops:      []string{"get", "head", "put", "delete", "list"},
		Settings: settings,
	}
}

func opened(t *testing.T, mn *peer.Mocknet, size int64) (wasmtier.Bucket, *served) {
	t.Helper()
	store := serving(t, mn)
	return openedOn(t, store, bucketGrant("shop/prod/QmBucket", size)), store
}

func openedOn(t *testing.T, store *served, grant invoke.Grant) wasmtier.Bucket {
	t.Helper()
	b, err := objects.New(store)
	require.NoError(t, err)
	bucket, err := b.OpenBucket(t.Context(), grant)
	require.NoError(t, err)
	return sending{t: t, Bucket: bucket}
}

// sending is a bucket as a workload calls it: what the storage service answered
// Unavailable, or what never reached it, is sent again.
type sending struct {
	t testing.TB
	wasmtier.Bucket
}

func (s sending) Get(ctx context.Context, key string) (wasmtier.Object, error) {
	return rpctest.Again(s.t, func() (wasmtier.Object, error) { return s.Bucket.Get(ctx, key) })
}

func (s sending) Head(ctx context.Context, key string) (wasmtier.Info, error) {
	return rpctest.Again(s.t, func() (wasmtier.Info, error) { return s.Bucket.Head(ctx, key) })
}

func (s sending) Put(ctx context.Context, key string, body []byte, contentType string, metadata []wasmtier.Metadata) (string, error) {
	return rpctest.Again(s.t, func() (string, error) { return s.Bucket.Put(ctx, key, body, contentType, metadata) })
}

func (s sending) Delete(ctx context.Context, key string) error {
	return rpctest.Sent(s.t, func() error { return s.Bucket.Delete(ctx, key) })
}

func (s sending) List(ctx context.Context, request wasmtier.ListRequest) (wasmtier.Listing, error) {
	return rpctest.Again(s.t, func() (wasmtier.Listing, error) { return s.Bucket.List(ctx, request) })
}

// A BUCKET'S VERSIONING AND EXPIRY REACH EVERY PUT: one that declares versioning has
// every version kept, any other has the storage service collect what it replaces, and
// lifecycle.expire is how long each version lives.
func TestABucketsVersioningAndExpiryReachItsPuts(t *testing.T) {
	mn := peertest.Net(t)
	store := serving(t, mn)
	grant := bucketGrant("shop/prod/QmVersioned", 0)
	grant.Settings[specs.StorageObjectKeyVersioning] = "true"
	grant.Settings[specs.StorageLifecycleKeyExpire] = strconv.FormatInt(int64(720*time.Hour), 10)
	versioned := openedOn(t, store, grant)
	plain := openedOn(t, store, bucketGrant("shop/prod/QmPlain", 0))

	_, err := versioned.Put(t.Context(), "k", []byte("v"), "", nil)
	require.NoError(t, err)
	_, err = plain.Put(t.Context(), "k", []byte("v"), "", nil)
	require.NoError(t, err)
	require.Len(t, store.put, 2)
	require.True(t, store.put[0].Versioned)
	require.Equal(t, 720*time.Hour, store.put[0].Expire)
	require.False(t, store.put[1].Versioned)
	require.Zero(t, store.put[1].Expire)
}

func TestABucketNeedsAStorageService(t *testing.T) {
	mn := peertest.Net(t)
	_, err := objects.New(nil)
	require.Error(t, err)

	b, err := objects.New(serving(t, mn))
	require.NoError(t, err)
	_, err = b.OpenBucket(t.Context(), bucketGrant("not-a-handle", 0))
	require.Error(t, err, "a handle that names no bucket")
}

func TestAnObjectIsItsBytesAndItsEtagIsItsContent(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	bucket, _ := opened(t, mn, 0)

	etag, err := bucket.Put(ctx, "receipts/1", []byte("paid"), "text/plain", []wasmtier.Metadata{{Name: "b", Value: "2"}, {Name: "a", Value: "1"}, {Name: "a", Value: "last"}})
	require.NoError(t, err)
	again, err := bucket.Put(ctx, "receipts/2", []byte("paid"), "", nil)
	require.NoError(t, err)
	require.Equal(t, etag, again, "the same content is the same etag")

	got, err := bucket.Get(ctx, "receipts/1")
	require.NoError(t, err)
	require.Equal(t, "paid", string(got.Body))
	require.Equal(t, etag, got.Info.ETag)
	require.Equal(t, int64(4), got.Info.Size)
	require.Equal(t, "text/plain", got.Info.ContentType)
	require.Equal(t, []wasmtier.Metadata{{Name: "a", Value: "last"}, {Name: "b", Value: "2"}}, got.Info.Metadata, "sorted, and a name given twice keeps the last")
	require.NotZero(t, got.Info.Modified)

	head, err := bucket.Head(ctx, "receipts/1")
	require.NoError(t, err)
	require.Equal(t, got.Info, head)

	_, err = bucket.Head(ctx, "absent")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	_, err = bucket.Get(ctx, "absent")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
}

func TestADeletedObjectIsGoneAndAMissingOneIsAMiss(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	bucket, _ := opened(t, mn, 0)
	_, err := bucket.Put(ctx, "k", []byte("v"), "", nil)
	require.NoError(t, err)

	require.NoError(t, bucket.Delete(ctx, "k"))
	_, err = bucket.Get(ctx, "k")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.ErrorIs(t, bucket.Delete(ctx, "k"), wasmtier.ErrNotFound)
}

func TestBucketsAreScopedByHandle(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	store := serving(t, mn)
	one := openedOn(t, store, bucketGrant("shop/prod/QmOne", 0))
	other := openedOn(t, store, bucketGrant("shop/prod/QmOther", 0))

	_, err := one.Put(ctx, "k", []byte("one"), "", nil)
	require.NoError(t, err)
	_, err = other.Get(ctx, "k")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
}

func TestWhatWouldNotFitInARowIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	bucket, _ := opened(t, mn, 0)

	_, err := bucket.Put(ctx, "", []byte("v"), "", nil)
	require.ErrorIs(t, err, objects.ErrNoName)
	require.ErrorIs(t, err, wasmtier.ErrBadRequest)

	many := make([]wasmtier.Metadata, 33)
	for i := range many {
		many[i] = wasmtier.Metadata{Name: fmt.Sprint("m", i), Value: "v"}
	}
	for name, put := range map[string]func() error{
		"a key over 1024 bytes":         func() error { _, err := bucket.Put(ctx, strings.Repeat("k", 1025), nil, "", nil); return err },
		"a content type over 256 bytes": func() error { _, err := bucket.Put(ctx, "k", nil, strings.Repeat("t", 257), nil); return err },
		"more than 32 metadata entries": func() error { _, err := bucket.Put(ctx, "k", nil, "", many); return err },
		"metadata over 2048 bytes": func() error {
			_, err := bucket.Put(ctx, "k", nil, "", []wasmtier.Metadata{{Name: "m", Value: strings.Repeat("v", 2048)}})
			return err
		},
	} {
		require.ErrorIs(t, put(), wasmtier.ErrBadRequest, name)
	}
}

func TestABucketRefusesToGrowPastItsSize(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	bucket, _ := opened(t, mn, 10)

	_, err := bucket.Put(ctx, "a", []byte("123456"), "", nil)
	require.NoError(t, err)
	_, err = bucket.Put(ctx, "b", []byte("123456"), "", nil)
	require.ErrorIs(t, err, wasmtier.ErrFull)

	_, err = bucket.Put(ctx, "a", []byte("1234567890"), "", nil)
	require.NoError(t, err, "replacing an object takes its old size off")

	unbounded, _ := opened(t, mn, 0)
	_, err = unbounded.Put(ctx, "big", make([]byte, 1<<16), "", nil)
	require.NoError(t, err, "no declared size is no ceiling")
}

// A VERSIONED BUCKET COUNTS EVERY VERSION IT KEEPS against its size: replacing an
// object there takes nothing off, since the old version is kept.
func TestAVersionedBucketCountsWhatItKeeps(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	grant := bucketGrant("shop/prod/QmKept", 10)
	grant.Settings[specs.StorageObjectKeyVersioning] = "true"
	bucket := openedOn(t, serving(t, mn), grant)

	_, err := bucket.Put(ctx, "a", []byte("123456"), "", nil)
	require.NoError(t, err)
	_, err = bucket.Put(ctx, "a", []byte("123456"), "", nil)
	require.ErrorIs(t, err, wasmtier.ErrFull, "a replaced version a bucket keeps was not counted")
	_, err = bucket.Put(ctx, "a", []byte("1234"), "", nil)
	require.NoError(t, err, "six kept and four more is ten")
}

// A PUT WHOSE ANSWER WAS LOST IS ONE VERSION, even asked again as a guest is told to
// ask again after `unavailable`: the bucket asks the service again under the put's
// id, and the service answers the version that put became instead of keeping a second
// and counting it against the bucket's size.
func TestAPutWhoseAnswerWasLostIsOneVersion(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	store := serving(t, mn)
	b, err := objects.New(store)
	require.NoError(t, err)
	grant := bucketGrant("shop/prod/QmLost", 10)
	grant.Settings[specs.StorageObjectKeyVersioning] = "true"
	bucket, err := b.OpenBucket(ctx, grant)
	require.NoError(t, err)

	store.lose(1)
	for range 3 {
		_, err = bucket.Put(ctx, "a", []byte("123456"), "", nil)
		if err == nil || errors.Is(err, wasmtier.ErrFull) || errors.Is(err, wasmtier.ErrBadRequest) {
			break
		}
		t.Logf("asked again after %v", err)
	}
	require.NoError(t, err)

	at, err := storage.NewAddress("shop", "prod", "QmLost", objects.Instance)
	require.NoError(t, err)
	versions, err := store.Versions(ctx, at, "a", 0)
	require.NoError(t, err)
	require.Len(t, versions, 1, "a put that may have landed was kept twice")
	held, err := store.Size(ctx, at)
	require.NoError(t, err)
	require.EqualValues(t, 6, held)
}

func TestAListingIsS3s(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	bucket, _ := opened(t, mn, 0)
	for _, key := range []string{"a/1", "a/2", "b/1", "c", "d"} {
		_, err := bucket.Put(ctx, key, []byte(key), "", nil)
		require.NoError(t, err)
	}

	all, err := bucket.List(ctx, wasmtier.ListRequest{})
	require.NoError(t, err)
	require.Len(t, all.Objects, 5)
	require.Equal(t, "a/1", all.Objects[0].Key, "in name order")

	under, err := bucket.List(ctx, wasmtier.ListRequest{Prefix: "a/"})
	require.NoError(t, err)
	require.Len(t, under.Objects, 2)

	folded, err := bucket.List(ctx, wasmtier.ListRequest{Delimiter: "/"})
	require.NoError(t, err)
	require.Equal(t, []string{"a/", "b/"}, folded.CommonPrefixes)
	require.Len(t, folded.Objects, 2)

	// A PAGE COUNTS PREFIXES AS KEYS, and resumes past every member of one.
	page, err := bucket.List(ctx, wasmtier.ListRequest{Delimiter: "/", MaxKeys: 1})
	require.NoError(t, err)
	require.True(t, page.Truncated)
	require.Equal(t, []string{"a/"}, page.CommonPrefixes)
	next, err := bucket.List(ctx, wasmtier.ListRequest{Delimiter: "/", MaxKeys: 1, Token: page.NextToken})
	require.NoError(t, err)
	require.Equal(t, []string{"b/"}, next.CommonPrefixes)

	capped, err := bucket.List(ctx, wasmtier.ListRequest{MaxKeys: 5000})
	require.NoError(t, err)
	require.Len(t, capped.Objects, 5, "an ask over S3's 1000 is S3's 1000")

	_, err = bucket.List(ctx, wasmtier.ListRequest{Token: "!!! not a token"})
	require.ErrorIs(t, err, objects.ErrBadContinuation)
}

func TestAStoreThatFailsIsNotAMiss(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	bucket, store := opened(t, mn, 10)
	_, err := bucket.Put(ctx, "k", []byte("v"), "", nil)
	require.NoError(t, err)
	down := errors.New("the storage service is down")

	store.fail(nil, down, nil, nil)
	_, err = bucket.Get(ctx, "k")
	require.ErrorIs(t, err, down, "the name is here and the bytes are not")
	require.NotErrorIs(t, err, wasmtier.ErrNotFound)

	store.fail(nil, nil, nil, down)
	_, err = bucket.Head(ctx, "k")
	require.ErrorIs(t, err, down)
	require.ErrorIs(t, bucket.Delete(ctx, "k"), down)

	store.fail(nil, nil, down, nil)
	_, err = bucket.List(ctx, wasmtier.ListRequest{})
	require.ErrorIs(t, err, down)
	_, err = bucket.Put(ctx, "k2", []byte("v"), "", nil)
	require.ErrorIs(t, err, down, "a ceiling that cannot be counted refuses the write")

	store.fail(down, nil, nil, nil)
	_, err = bucket.Put(ctx, "k2", []byte("v"), "", nil)
	require.ErrorIs(t, err, down)
}
