package worker

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databaseService "github.com/taubyte/tau/services/database"
)

// openedKVs is a kv seam that remembers being opened.
type openedKVs struct{ opened int }

func (o *openedKVs) OpenKV(context.Context, invoke.Grant) (wasmtier.KV, error) {
	o.opened++
	return nil, nil
}

// quietDatabase is a database service that has started and does not listen yet.
type quietDatabase struct{}

func (quietDatabase) Descriptor() service.Descriptor {
	return service.Descriptor{Name: databaseService.Descriptor.Name}
}
func (quietDatabase) Start(context.Context) error { return nil }
func (quietDatabase) Close() error                { return nil }

// listeningDatabase is a database service serving its kv seam on the node it was
// made on.
type listeningDatabase struct {
	quietDatabase
	h   service.Host
	kvs *openedKVs
}

func (l listeningDatabase) Start(context.Context) error {
	l.h.Serve(databaseService.Protocol, l)
	return nil
}
func (l listeningDatabase) Local() wasmtier.KVs { return l.kvs }
func (listeningDatabase) Held() int             { return 0 }

func TestAKvOpensOnTheDatabaseServiceOnceItListens(t *testing.T) {
	ctx := t.Context()
	grant := invoke.Grant{Handle: "shop/prod/sessions"}

	// No database service on the node: its own engines.
	alone := servicetest.New(t, peertest.Net(t))
	own := &openedKVs{}
	_, err := (&Service{host: servicetest.As(alone, Name)}).kvBacking(own).OpenKV(ctx, grant)
	require.NoError(t, err)
	require.Equal(t, 1, own.opened)

	// One that started and does not listen yet is waited for, not stood in for.
	beside := servicetest.New(t, peertest.Net(t))
	beside.Start(t, databaseService.Descriptor.Name, quietDatabase{})
	own = &openedKVs{}
	kvs := (&Service{host: servicetest.As(beside, Name)}).kvBacking(own)
	_, err = kvs.OpenKV(ctx, grant)
	require.ErrorIs(t, err, ErrDatabaseStarting)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.Zero(t, own.opened)

	// Once one listens, a kv opens on it.
	served := &openedKVs{}
	listening := servicetest.New(t, peertest.Net(t))
	listening.Start(t, databaseService.Descriptor.Name, listeningDatabase{h: listening.For(t, databaseService.Descriptor.Name), kvs: served})
	own = &openedKVs{}
	_, err = (&Service{host: servicetest.As(listening, Name)}).kvBacking(own).OpenKV(ctx, grant)
	require.NoError(t, err)
	require.Equal(t, 1, served.opened)
	require.Zero(t, own.opened)
}
