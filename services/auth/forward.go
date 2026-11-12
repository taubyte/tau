package auth

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
)

// sentHeader marks a request one auth node sent on to the node leading auth's
// database. Sent again, it would be chasing leadership round the group; it is
// refused instead, to be retried.
const sentHeader = "Tau-Auth-Sent"

var (
	errMoving   = errors.New("auth: the leadership of auth's database is moving")
	errNoLeader = errors.New("auth: auth's database has no leader to write it")
)

// leader is a connection to the auth node leading auth's database, when that is
// another; nil when this node leads.
func (s *Service) leader(h http.Header) (*rpc.Client, error) {
	if s.db.group.IsLeader() {
		return nil, nil
	}
	if h.Get(sentHeader) != "" {
		return nil, connect.NewError(connect.CodeUnavailable, errMoving)
	}
	id, err := s.db.group.Leader()
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.Join(errNoLeader, err))
	}
	conn, err := rpc.NewClient(s.host, id, Protocol)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return conn, nil
}

// onLeader makes a call that writes on the node leading auth's database, with the
// caller's token, when this node does not lead it; sent says it was.
func onLeader[C, Req, Res any](
	ctx context.Context, s *Service, req *connect.Request[Req],
	client func(connect.HTTPClient, string, ...connect.ClientOption) C,
	call func(C, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
) (res *connect.Response[Res], sent bool, err error) {
	conn, err := s.leader(req.Header())
	if err != nil || conn == nil {
		return nil, err != nil, err
	}
	defer conn.Close()
	out := connect.NewRequest(req.Msg)
	if a := req.Header().Get("Authorization"); a != "" {
		out.Header().Set("Authorization", a)
	}
	out.Header().Set(sentHeader, "1")
	res, err = call(client(conn.HTTP(), conn.URL(), codec.Option()), ctx, out)
	return res, true, err
}
