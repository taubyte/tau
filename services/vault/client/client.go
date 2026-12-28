// Package client is how other services reach the vault.
package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	invokesecret "github.com/taubyte/tau/pkg/invoke/secret"
	"github.com/taubyte/tau/pkg/proto/codec"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	vaultv1 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1/vaultv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/specs"
)

// Protocol is the libp2p protocol id the vault listens on, walked off the schema.
var Protocol = rpc.Protocol(vaultv1connect.VaultServiceName)

var (
	// ErrUnreachable is a client that finds no vault node to ask.
	ErrUnreachable = errors.New("vault: no vault node is reachable")
	// ErrNotSet is a secret that is not set.
	ErrNotSet = errors.New("vault: not set")
)

// Client is how a project's secrets are reached: by control for the project, and by
// the services that serve its resources, a worker, a builder, a gateway or a proxy. A
// secret it reads from a vault elsewhere is cached until the vault node it was read
// from says it changed, or the session it was bound to ends (pkg/protocolcache): a
// worker holds a secret for as long as the resource using it, and never reads it
// again while nothing changes it. The vault on its own node is read directly.
type Client struct {
	n       taupeer.Node
	w       *protocolcache.Watcher[*node]
	secrets *protocolcache.Cache[*node, secretRead, []byte]

	mu    sync.Mutex
	conns map[peer.ID]*rpc.Client
}

// New is the vault as a client on n reaches it: the vault on n when it runs one,
// called in memory, else the nodes discovery finds serving it.
func New(n taupeer.Node) *Client {
	w := protocolcache.NewWatcher[*node](vaults{n}, protocolcache.DefaultWatcherLimits)
	return &Client{
		n: n, w: w,
		secrets: protocolcache.NewCache[*node, secretRead, []byte](w, protocolcache.DefaultCacheLimits, absences{}),
		conns:   map[peer.ID]*rpc.Client{},
	}
}

// Close ends every session and forgets every secret.
func (c *Client) Close() error {
	c.w.Close()
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, conn := range c.conns {
		conn.Close()
		delete(c.conns, id)
	}
	return nil
}

// Sessions is how many vault nodes this client holds a live session with.
func (c *Client) Sessions() int { return c.w.Live() }

// Cached is how many secrets this client holds.
func (c *Client) Cached() int { return c.secrets.Len() }

// Watched is how many of them a live session holds, each to go when its session
// ends.
func (c *Client) Watched() int { return c.secrets.Watched() }

// Dialled is whether this client holds a connection to the vault on id.
func (c *Client) Dialled(id peer.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.conns[id]
	return ok
}

// vaults is where a reader finds the vault nodes it caches secrets through.
type vaults struct{ n taupeer.Node }

func (v vaults) Found() ([]peer.ID, error) {
	ids := discovery.Find(v.n, Protocol).Known()
	if len(ids) == 0 {
		return nil, ErrUnreachable
	}
	return ids, nil
}

func (v vaults) Dial(id peer.ID) (*node, error) {
	conn, err := rpc.NewClient(v.n.Host(), id, Protocol)
	if err != nil {
		return nil, err
	}
	return &node{conn: conn, svc: vaultv1connect.NewVaultServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// node is one vault node a reader caches secrets through.
type node struct {
	conn *rpc.Client
	svc  vaultv1connect.VaultServiceClient
}

func (n *node) Watch(ctx context.Context) (protocolcache.Stream, error) {
	return n.svc.Watch(ctx, connect.NewRequest(&protocolcachev1.WatchRequest{}))
}

func (n *node) Forget(ctx context.Context, session string, entries []uint64) error {
	_, err := n.svc.Forget(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: session, Entries: entries}))
	return err
}

func (n *node) Close() error {
	n.conn.Close()
	return nil
}

// secretRead is one secret a reader caches.
type secretRead struct{ project, environment, name string }

func (r secretRead) From(ctx context.Context, n *node, b protocolcache.Bind) ([]byte, bool, error) {
	req := connect.NewRequest(ref(r.project, r.environment, r.name))
	b.On(req.Header())
	res, err := n.svc.Get(ctx, req)
	if err != nil {
		return nil, false, err
	}
	bound := protocolcache.WasBound(res.Header(), nil)
	if !res.Msg.GetFound() {
		return nil, bound, ErrNotSet
	}
	return res.Msg.GetValue(), bound, nil
}

// absences is what a reader caches of a secret not set: that it is not.
type absences struct{}

func (absences) Answer(err error) bool { return errors.Is(err, ErrNotSet) }

// unary is the part of the vault a client calls without a stream.
type unary interface {
	Set(context.Context, *connect.Request[vaultv1.SetRequest]) (*connect.Response[vaultv1.Empty], error)
	Get(context.Context, *connect.Request[vaultv1.Ref]) (*connect.Response[vaultv1.Secret], error)
	List(context.Context, *connect.Request[vaultv1.Scope]) (*connect.Response[vaultv1.Names], error)
	Delete(context.Context, *connect.Request[vaultv1.Ref]) (*connect.Response[vaultv1.Empty], error)
}

func (c *Client) at(id peer.ID) (unary, error) {
	conn, err := c.conn(id)
	if err != nil {
		return nil, err
	}
	return vaultv1connect.NewVaultServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

func (c *Client) conn(id peer.ID) (*rpc.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conn, ok := c.conns[id]; ok {
		return conn, nil
	}
	conn, err := rpc.NewClient(c.n.Host(), id, Protocol)
	if err != nil {
		return nil, err
	}
	c.conns[id] = conn
	return conn, nil
}

// first calls fn on the vault's nodes in turn until one answers; an answer about the
// request is the answer. While no vault node is found, or none it called was reached,
// it asks again as the node's rpc.Retry says a client waits for a service it cannot
// reach yet. A call that reached a vault is never repeated.
func (c *Client) first(ctx context.Context, fn func(api unary) error) error {
	var err error
	// Do's own error is the last attempt's, which err holds.
	rpc.RetryOf(c.n).Do(ctx, func() error {
		var reached bool
		reached, err = c.once(fn)
		if reached {
			return nil
		}
		return err
	})
	return err
}

// once is first's one pass over the vault nodes found, and whether any call in it
// reached a vault.
func (c *Client) once(fn func(api unary) error) (bool, error) {
	known, err := vaults{c.n}.Found()
	if err != nil {
		return false, err
	}
	var (
		failures []error
		reached  bool
	)
	for _, id := range known {
		api, err := c.at(id)
		if err == nil {
			err = fn(api)
		}
		if err == nil || connect.CodeOf(err) == connect.CodeInvalidArgument {
			return true, err
		}
		reached = reached || !rpc.Unreached(err)
		failures = append(failures, fmt.Errorf("%s: %w", id, err))
	}
	return reached, fmt.Errorf("%w: %w", ErrUnreachable, errors.Join(failures...))
}

// unreached is a read that reached no vault: none was found, or none found could be
// dialled or reached.
func unreached(err error) bool {
	return errors.Is(err, ErrUnreachable) || errors.Is(err, protocolcache.ErrUnreached) || rpc.Unreached(err)
}

func ref(project, environment, name string) *vaultv1.Ref {
	return &vaultv1.Ref{Project: project, Environment: environment, Name: name}
}

// Secret is a secret's value, cached from an earlier read while nothing changed it.
// A secret not set is ErrNotSet, a refusal, never an empty value.
func (c *Client) Secret(ctx context.Context, project, environment, name string) (string, error) {
	v, err := c.value(ctx, project, environment, name)
	return string(v), err
}

// SecretFor is the value a workload's grant names, read when the guest asks: a
// secret not set is the guest's own "nothing is set".
func (c *Client) SecretFor(ctx context.Context, grant invoke.Grant) ([]byte, error) {
	project, environment, id := specs.SplitHandle(grant.Handle)
	if project == "" || environment == "" || id == "" {
		return nil, fmt.Errorf("vault: %q does not address a secret", grant.Handle)
	}
	v, err := c.value(ctx, project, environment, id)
	if errors.Is(err, ErrNotSet) {
		return nil, fmt.Errorf("%w: %w", invokesecret.ErrNotSet, err)
	}
	return v, err
}

// value is a secret's value, read again as the node's rpc.Retry says while the read
// reaches no vault.
func (c *Client) value(ctx context.Context, project, environment, name string) ([]byte, error) {
	var (
		v   []byte
		err error
	)
	// Do's own error is the last attempt's, which err holds.
	rpc.RetryOf(c.n).Do(ctx, func() error {
		v, err = c.secrets.Get(ctx, secretRead{project, environment, name})
		if unreached(err) {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return bytes.Clone(v), nil
}

// Forget drops a secret this client caches, when the resource that read it ends.
func (c *Client) Forget(project, environment, name string) {
	c.secrets.Forget(secretRead{project, environment, name})
}

// Set sets a secret.
func (c *Client) Set(ctx context.Context, project, environment, name string, value []byte) error {
	return c.first(ctx, func(api unary) error {
		_, err := api.Set(ctx, connect.NewRequest(&vaultv1.SetRequest{Ref: ref(project, environment, name), Value: value}))
		return err
	})
}

// Delete deletes a secret.
func (c *Client) Delete(ctx context.Context, project, environment, name string) error {
	return c.first(ctx, func(api unary) error {
		_, err := api.Delete(ctx, connect.NewRequest(ref(project, environment, name)))
		return err
	})
}

// List is the names of a project environment's secrets.
func (c *Client) List(ctx context.Context, project, environment string) ([]string, error) {
	var names []string
	err := c.first(ctx, func(api unary) error {
		res, err := api.List(ctx, connect.NewRequest(&vaultv1.Scope{Project: project, Environment: environment}))
		if err == nil {
			names = res.Msg.GetNames()
		}
		return err
	})
	return names, err
}
