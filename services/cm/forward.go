package cm

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
)

// sentHeader marks a request one cm node sent on to the node leading cm's
// database. Sent again, it would be chasing leadership round the group; it is
// refused instead, to be retried.
const sentHeader = "Tau-Cm-Sent"

var (
	errMoving   = errors.New("cm: the leadership of cm's database is moving")
	errNoLeader = errors.New("cm: cm's database has no leader to write it")
)

// leader is a connection to the cm node leading cm's database, when that is
// another; nil when this node leads. h is the request being handled, nil for a
// write of this node's own.
func (s *Store) leader(h http.Header) (*rpc.Client, error) {
	if s.group.IsLeader() {
		return nil, nil
	}
	if h != nil && h.Get(sentHeader) != "" {
		return nil, connect.NewError(connect.CodeUnavailable, errMoving)
	}
	id, err := s.group.Leader()
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.Join(errNoLeader, err))
	}
	conn, err := rpc.NewClient(s.host, id, Protocol)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return conn, nil
}

// sent is msg as a request sent on to the leader.
func sent[T any](msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set(sentHeader, "1")
	return req
}

// onLeader makes a call that writes on the node leading cm's database, when this
// node does not lead it; sent says it was. h is the request being handled.
func onLeader[C, Req, Res any](
	ctx context.Context, s *Store, h http.Header, msg *Req,
	client func(connect.HTTPClient, string, ...connect.ClientOption) C,
	call func(C, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
) (res *connect.Response[Res], forwarded bool, err error) {
	conn, err := s.leader(h)
	if err != nil || conn == nil {
		return nil, err != nil, err
	}
	defer conn.Close()
	res, err = call(client(conn.HTTP(), conn.URL(), codec.Option()), ctx, sent(msg))
	return res, true, err
}
