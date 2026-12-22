package cm

import (
	"context"
	"net/http"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/raftsql"
)

// leader is a connection to the cm node leading cm's database, when that is
// another; nil when this node leads. h is the request being handled, nil for a
// write of this node's own.
func (s *Store) leader(h http.Header) (*rpc.Client, error) {
	return raftsql.Leading{Group: s.group, Host: s.host, Protocol: Protocol, Name: Name}.Writer(h)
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
	res, err = call(client(conn.HTTP(), conn.URL(), codec.Option()), ctx, raftsql.Sent(msg))
	return res, true, err
}
