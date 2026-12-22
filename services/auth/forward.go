package auth

import (
	"context"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/raftsql"
)

// leading is auth's database as a write reaches the node leading it.
func (s *Service) leading() raftsql.Leading {
	return raftsql.Leading{Group: s.db.group, Host: s.host, Protocol: Protocol, Name: Database}
}

// onLeader makes a call that writes on the node leading auth's database, with the
// caller's token, when this node does not lead it; sent says it was.
func onLeader[C, Req, Res any](
	ctx context.Context, s *Service, req *connect.Request[Req],
	client func(connect.HTTPClient, string, ...connect.ClientOption) C,
	call func(C, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
) (res *connect.Response[Res], sent bool, err error) {
	conn, err := s.leading().Writer(req.Header())
	if err != nil || conn == nil {
		return nil, err != nil, err
	}
	defer conn.Close()
	out := raftsql.Sent(req.Msg)
	if a := req.Header().Get("Authorization"); a != "" {
		out.Header().Set("Authorization", a)
	}
	res, err = call(client(conn.HTTP(), conn.URL(), codec.Option()), ctx, out)
	return res, true, err
}
