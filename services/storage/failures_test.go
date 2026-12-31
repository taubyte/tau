package storage

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect"
	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/query"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/services/storage/client"
)

// Paths where the layer below misbehaves. Every one must be an error, never a zero,
// an empty list or a skipped row.

// midScanFailure returns entries whose second carries an error, which is how a
// datastore reports a failure that happens after the query was accepted.
type midScanFailure struct{ Datastore }

func (m midScanFailure) Query(_ context.Context, q query.Query) (query.Results, error) {
	return query.ResultsWithEntries(q, []query.Entry{}), nil
}

// erroringScan is the real shape: a Results channel carrying a Result whose
// Error is set.
type erroringScan struct{ Datastore }

func (e erroringScan) Query(_ context.Context, q query.Query) (query.Results, error) {
	return query.ResultsWithContext(q, func(_ context.Context, out chan<- query.Result) {
		out <- query.Result{Error: errInjected}
	}), nil
}

// roguePrefix answers with a row that is NOT under the namespace it was asked
// for. No backend in the tree does this; the point is that if one did, every
// reader here would refuse rather than mis-sum or mis-parse.
type roguePrefix struct {
	Datastore
	key string
}

func (r roguePrefix) Query(_ context.Context, q query.Query) (query.Results, error) {
	return query.ResultsWithEntries(q, []query.Entry{{Key: r.key, Value: []byte("1")}}), nil
}

// selectiveFailure fails one namespace and passes everything else through.
type selectiveFailure struct {
	Datastore
	queryPrefix  string
	deletePrefix string
}

func (s selectiveFailure) Query(ctx context.Context, q query.Query) (query.Results, error) {
	if s.queryPrefix != "" && strings.HasPrefix(q.Prefix, s.queryPrefix) {
		return nil, errInjected
	}
	return s.Datastore.Query(ctx, q)
}

func (s selectiveFailure) Delete(ctx context.Context, k ds.Key) error {
	if s.deletePrefix != "" && strings.HasPrefix(k.String(), s.deletePrefix) {
		return errInjected
	}
	return s.Datastore.Delete(ctx, k)
}

func TestAScanThatFailsPartwayIsAnErrorNotAnEmptyResult(t *testing.T) {
	ctx := context.Background()
	a := addr(t)
	i := index{store: erroringScan{Datastore: newOrderedMem()}}

	_, err := i.Current(ctx, a, "obj")
	require.ErrorIs(t, err, errInjected, "an object with a failing scan must not read as missing")
	_, err = i.Versions(ctx, a, "obj", 0)
	require.ErrorIs(t, err, errInjected)
	_, err = i.Usage(ctx, a)
	require.ErrorIs(t, err, errInjected)

	l, err := NewLocal(erroringScan{Datastore: newOrderedMem()}, nil)
	require.NoError(t, err)
	_, err = l.References(ctx)
	require.ErrorIs(t, err, errInjected)
}

func TestAnEmptyScanIsNotFoundRatherThanAnError(t *testing.T) {
	ctx := context.Background()
	a := addr(t)
	i := index{store: midScanFailure{Datastore: newOrderedMem()}}

	_, err := i.Current(ctx, a, "obj")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestARowOutsideItsNamespaceIsRefused(t *testing.T) {
	ctx := context.Background()
	a := addr(t)

	i := index{store: roguePrefix{Datastore: newOrderedMem(), key: "/somewhere/else"}}
	_, err := i.Usage(ctx, a)
	require.ErrorIs(t, err, ErrNotThisServicesRow)

	_, err = NewLocal(newOrderedMem(), nil)
	require.NoError(t, err)

	rogue, err := NewLocal(roguePrefix{Datastore: newOrderedMem(), key: localSeen + "/a/b"}, nil)
	require.NoError(t, err)
	_, err = rogue.Seen(ctx)
	require.ErrorIs(t, err, ErrNotThisServicesRow)
}

func TestACorruptRowUnderOneRootIsAnError(t *testing.T) {
	ctx := context.Background()
	store := newOrderedMem()
	l, err := NewLocal(store, nil)
	require.NoError(t, err)

	root := testCID(t, "root")
	seg, err := cidSegment(root)
	require.NoError(t, err)
	require.NoError(t, store.Put(ctx, ds.RawKey(localRefs+"/"+seg+"/a.b.c.d/zz/ffffffffffffffff"), []byte("1")))

	_, err = l.ReferencesTo(ctx, root)
	require.Error(t, err)
}

func TestAnObservationRefusesAnUnencodableName(t *testing.T) {
	ctx := context.Background()
	l, _ := newLocal(t, newFixedClock(0))
	a := addr(t)

	_, err := l.Superseded(ctx, a, "", 1)
	require.ErrorIs(t, err, ErrEmptyObjectName)
	_, err = l.Absent(ctx, a, "", 1)
	require.ErrorIs(t, err, ErrEmptyObjectName)
	_, _, err = l.Observed(ctx, a, "", 1)
	require.ErrorIs(t, err, ErrEmptyObjectName)
	require.ErrorIs(t, l.Present(ctx, a, "", 1), ErrEmptyObjectName)
	require.ErrorIs(t, l.Collected(ctx, a, "", 1), ErrEmptyObjectName)
}

func TestAFailedObservationWriteIsAnError(t *testing.T) {
	ctx := context.Background()
	store := newOrderedMem()
	store.failPut = func(key string) error {
		if strings.HasPrefix(key, localSuperseded) {
			return errInjected
		}
		return nil
	}
	l, err := NewLocal(store, nil)
	require.NoError(t, err)

	_, err = l.Superseded(ctx, addr(t), "gone", 1)
	require.ErrorIs(t, err, errInjected)
	superseded, _, err := l.Observed(ctx, addr(t), "gone", 1)
	require.NoError(t, err)
	require.True(t, superseded.IsZero(), "a write that failed was recorded")
}

func TestAtRefusesAForeignRowAtTheStamp(t *testing.T) {
	ctx := context.Background()
	store := newOrderedMem()
	i := index{store: store}
	a := addr(t)

	prefix, err := objectPrefix(a, "obj")
	require.NoError(t, err)
	require.NoError(t, store.Put(ctx, ds.RawKey(prefix+"/"+stampSegment(5)+"/!!"), []byte("junk")))

	_, err = i.At(ctx, a, "obj", 5)
	require.ErrorIs(t, err, ErrNotThisServicesRow)
}

func TestARefusedRequestIsTheRefusalAtTheCaller(t *testing.T) {
	ctx := t.Context()
	at := assetsOf(t, "site-code")
	remote := newCluster(t, 1, fixedCatalog{at}).client(t, 0, 0)

	var nowhere Address
	_, err := remote.Versions(ctx, nowhere, "build-1", 0)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", err)
	_, err = remote.Delete(ctx, nowhere, "build-1")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", err)
	_, err = remote.Size(ctx, nowhere)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", err)
	_, err = remote.Read(ctx, "not-a-cid")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", err)
}

func TestAVersionHasAnAddressANameAndAWriter(t *testing.T) {
	at := assetsOf(t, "site-code")
	var nowhere Address
	_, err := client.NewVersion(nowhere, "build-1", 1, VersionRecord{Writer: "w"})
	require.ErrorIs(t, err, ErrNoAddress)
	_, err = client.NewVersion(at, "", 1, VersionRecord{Writer: "w"})
	require.ErrorIs(t, err, ErrEmptyObjectName)
	_, err = client.NewVersion(at, "build-1", 1, VersionRecord{})
	require.ErrorIs(t, err, ErrEmptyIdentity)
}
