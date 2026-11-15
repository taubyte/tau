package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	invokesecret "github.com/taubyte/tau/pkg/invoke/secret"
	"github.com/taubyte/tau/pkg/proto/codec"
	vaultv2 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/vault/v2/vaultv2connect"
	"github.com/taubyte/tau/pkg/specs"
)

var (
	// ErrNoVault is a client that finds no vault node to ask.
	ErrNoVault = errors.New("vault: no vault node is reachable")
	// ErrNotSet is a secret that is not set.
	ErrNotSet = errors.New("vault: not set")
)

// Client is how a project's secrets are reached: by control for the project, and by
// the services that serve its resources, a worker, a builder, a gateway or a proxy. A
// secret it reads is kept until the vault node it was read from says it changed, or
// the session it was bound to ends: a worker holds a secret for as long as the
// resource using it, and never reads it again while nothing changes it.
type Client struct {
	h service.Host

	mu       sync.Mutex
	conns    map[peer.ID]*rpc.Client
	cache    map[string]*cached
	watching map[peer.ID]*watching
	// changes counts what each session was told changed, per secret, so a read
	// whose answer a change overtook is not kept.
	changes map[string]uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// cached is a secret's value, the project environment it is of, and the node whose
// session it is bound to.
type cached struct {
	value                []byte
	project, environment string
	on                   peer.ID
}

// watching is a session on one vault node.
type watching struct {
	id    string
	ready chan struct{}
	err   error
	stop  func()
}

// NewClient is the vault as h reaches it: the vault on its own node when it runs
// one, called directly, else the nodes discovery finds serving it.
func NewClient(h service.Host) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	return &Client{h: h, conns: map[peer.ID]*rpc.Client{}, cache: map[string]*cached{}, watching: map[peer.ID]*watching{}, changes: map[string]uint64{}, ctx: ctx, cancel: cancel}
}

// Close ends every session and forgets every secret.
func (c *Client) Close() error {
	c.cancel()
	c.mu.Lock()
	for _, w := range c.watching {
		w.stop()
	}
	c.mu.Unlock()
	c.wg.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.cache {
		clear(v.value)
		delete(c.cache, k)
	}
	for id, conn := range c.conns {
		conn.Close()
		delete(c.conns, id)
	}
	return nil
}

// unary is the part of the vault a client calls without a stream: the generated
// client, or the handler of the vault beside it.
type unary interface {
	Set(context.Context, *connect.Request[vaultv2.SetRequest]) (*connect.Response[vaultv2.Empty], error)
	Get(context.Context, *connect.Request[vaultv2.Ref]) (*connect.Response[vaultv2.Secret], error)
	List(context.Context, *connect.Request[vaultv2.Scope]) (*connect.Response[vaultv2.Names], error)
	Delete(context.Context, *connect.Request[vaultv2.Ref]) (*connect.Response[vaultv2.Empty], error)
}

// local is the vault on this node, when it runs one.
func (c *Client) local(id peer.ID) (*server, bool) {
	if id != c.h.Peer().ID() {
		return nil, false
	}
	return service.Local[*server](c.h, Protocol)
}

func (c *Client) at(id peer.ID) (unary, error) {
	if srv, ok := c.local(id); ok {
		return &vaultHandler{srv}, nil
	}
	conn, err := c.conn(id)
	if err != nil {
		return nil, err
	}
	return vaultv2connect.NewVaultServiceClient(conn.HTTP(), conn.URL(), codec.Option()), nil
}

func (c *Client) conn(id peer.ID) (*rpc.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if conn, ok := c.conns[id]; ok {
		return conn, nil
	}
	conn, err := rpc.NewClient(c.h.Peer().Host(), id, Protocol)
	if err != nil {
		return nil, err
	}
	c.conns[id] = conn
	return conn, nil
}

// first calls fn on the vault's nodes in turn until one answers; an answer about the
// request is the answer.
func (c *Client) first(fn func(id peer.ID, api unary) error) error {
	known := c.h.Find(Protocol).Known()
	if len(known) == 0 {
		return ErrNoVault
	}
	var failures []error
	for _, id := range known {
		api, err := c.at(id)
		if err == nil {
			err = fn(id, api)
		}
		if err == nil || connect.CodeOf(err) == connect.CodeInvalidArgument {
			return err
		}
		failures = append(failures, fmt.Errorf("%s: %w", id, err))
	}
	return fmt.Errorf("%w: %w", ErrNoVault, errors.Join(failures...))
}

func ref(project, environment, name string) *vaultv2.Ref {
	return &vaultv2.Ref{Project: project, Environment: environment, Name: name}
}

// Secret is a secret's value, kept from an earlier read while nothing changed it.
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

func (c *Client) value(ctx context.Context, project, environment, name string) ([]byte, error) {
	r := ref(project, environment, name)
	key := refKey(r)
	c.mu.Lock()
	if v, ok := c.cache[key]; ok {
		c.mu.Unlock()
		return bytes.Clone(v.value), nil
	}
	c.mu.Unlock()

	var out []byte
	err := c.first(func(id peer.ID, api unary) error {
		req := connect.NewRequest(r)
		session, serr := c.session(ctx, id)
		if serr == nil {
			req.Header().Set(sessionHeader, session)
		}
		c.mu.Lock()
		before := c.changes[key]
		c.mu.Unlock()
		res, err := api.Get(ctx, req)
		if err != nil {
			return err
		}
		if !res.Msg.GetFound() {
			return ErrNotSet
		}
		out = res.Msg.GetValue()
		if res.Header().Get(boundHeader) != "" {
			c.mu.Lock()
			// A change told while the answer was on its way overtook it: keep nothing.
			if w, ok := c.watching[id]; ok && w.id == session && c.changes[key] == before {
				c.cache[key] = &cached{value: bytes.Clone(out), project: project, environment: environment, on: id}
			}
			c.mu.Unlock()
		}
		return nil
	})
	return out, err
}

// ForgetDeployment drops every secret this client keeps of a project environment,
// when the resources that read them end.
func (c *Client) ForgetDeployment(project, environment string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, v := range c.cache {
		if v.project == project && v.environment == environment {
			c.changes[key]++
			clear(v.value)
			delete(c.cache, key)
		}
	}
}

func (c *Client) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changes[key]++
	if v, ok := c.cache[key]; ok {
		clear(v.value)
		delete(c.cache, key)
	}
}

// dropAll drops every secret bound to w, node's session, which has ended.
func (c *Client) dropAll(node peer.ID, w *watching) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, v := range c.cache {
		if v.on == node {
			clear(v.value)
			delete(c.cache, key)
		}
	}
	if c.watching[node] == w {
		delete(c.watching, node)
	}
}

// Set sets a secret.
func (c *Client) Set(ctx context.Context, project, environment, name string, value []byte) error {
	return c.first(func(_ peer.ID, api unary) error {
		_, err := api.Set(ctx, connect.NewRequest(&vaultv2.SetRequest{Ref: ref(project, environment, name), Value: value}))
		return err
	})
}

// Delete deletes a secret.
func (c *Client) Delete(ctx context.Context, project, environment, name string) error {
	return c.first(func(_ peer.ID, api unary) error {
		_, err := api.Delete(ctx, connect.NewRequest(ref(project, environment, name)))
		return err
	})
}

// List is the names of a project environment's secrets.
func (c *Client) List(ctx context.Context, project, environment string) ([]string, error) {
	var names []string
	err := c.first(func(_ peer.ID, api unary) error {
		res, err := api.List(ctx, connect.NewRequest(&vaultv2.Scope{Project: project, Environment: environment}))
		if err == nil {
			names = res.Msg.GetNames()
		}
		return err
	})
	return names, err
}

// session is this client's session on node, opened on first use.
func (c *Client) session(ctx context.Context, node peer.ID) (string, error) {
	c.mu.Lock()
	w, ok := c.watching[node]
	if !ok {
		wctx, cancel := context.WithCancel(c.ctx)
		w = &watching{ready: make(chan struct{}), stop: cancel}
		c.watching[node] = w
		c.wg.Add(1)
		go c.watch(wctx, node, w)
	}
	c.mu.Unlock()
	select {
	case <-w.ready:
		return w.id, w.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// watch holds a session on node until it ends, dropping what it is told changed,
// and everything bound to it once it ends.
func (c *Client) watch(ctx context.Context, node peer.ID, w *watching) {
	defer c.wg.Done()
	defer c.dropAll(node, w)
	defer w.stop()

	if srv, ok := c.local(node); ok {
		c.watchLocal(ctx, srv, w)
		return
	}
	conn, err := c.conn(node)
	if err != nil {
		w.err = err
		close(w.ready)
		return
	}
	stream, err := vaultv2connect.NewVaultServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Watch(ctx, connect.NewRequest(&vaultv2.WatchRequest{}))
	if err != nil {
		w.err = err
		close(w.ready)
		return
	}
	defer stream.Close()
	if !stream.Receive() || stream.Msg().GetReady() == nil {
		w.err = errors.Join(errors.New("vault: a session that did not open"), stream.Err())
		close(w.ready)
		return
	}
	w.id = stream.Msg().GetReady().GetSession()
	close(w.ready)
	for stream.Receive() {
		for _, r := range stream.Msg().GetChanged().GetRefs() {
			c.drop(refKey(r))
		}
	}
}

// watchLocal holds a session on the vault beside this client.
func (c *Client) watchLocal(ctx context.Context, srv *server, w *watching) {
	s, err := srv.watches.Open()
	if err != nil {
		w.err = err
		close(w.ready)
		return
	}
	defer srv.watches.Close(s)
	w.id = s.ID
	close(w.ready)
	for {
		select {
		case <-ctx.Done():
			return
		case <-srv.ctx.Done():
			return
		case <-s.Wake():
			for _, changed := range s.Take() {
				c.drop(refKey(changed.ref()))
			}
		}
	}
}
