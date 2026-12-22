package raftsql

import (
	"errors"
	"fmt"
	"net/http"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/raft"
)

// SentHeader marks a write one node sent on to the node leading a database. Sent
// again, it would be chasing leadership round the group; it is refused instead, to
// be retried.
const SentHeader = "Tau-Sent"

var (
	// ErrMoving is a write sent on to a node that no longer leads.
	ErrMoving = errors.New("the database's leadership is moving")

	// ErrNoLeader is a write while the group has no leader.
	ErrNoLeader = errors.New("the database has no leader to write it")
)

// Leading is a database's raft group as a write reaches the node leading it: dialled
// from Host, on Protocol. Name says whose database a refusal is about.
type Leading struct {
	Group    raft.Cluster
	Host     host.Host
	Protocol protocol.ID
	Name     string
}

// Writer is a connection to the node leading the group when another node leads it;
// nil when this one does. h is the request being handled, nil for a write of this
// node's own: one already sent on is refused rather than sent again. Every refusal is
// Unavailable, which a caller retries.
func (l Leading) Writer(h http.Header) (*rpc.Client, error) {
	if l.Group.IsLeader() {
		return nil, nil
	}
	if h != nil && h.Get(SentHeader) != "" {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: %w", l.Name, ErrMoving))
	}
	id, err := l.Group.Leader()
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s: %w", l.Name, errors.Join(ErrNoLeader, err)))
	}
	conn, err := rpc.NewClient(l.Host, id, l.Protocol)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return conn, nil
}

// Writer is a connection to the node leading d, on d's protocol, as Leading's.
func (d *Database) Writer(h http.Header) (*rpc.Client, error) {
	return Leading{Group: d.group, Host: d.sync.node.Host(), Protocol: d.sync.protocol, Name: d.sync.name}.Writer(h)
}

// Sent is msg as a request sent on to the node leading a database.
func Sent[T any](msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set(SentHeader, "1")
	return req
}
