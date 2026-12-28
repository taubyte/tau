package client

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
)

var (
	// ErrBadDeployment is a deployment that is not a project id and an environment, or
	// a resource of one that is not a resource id.
	ErrBadDeployment = errors.New("cm: a deployment is a project id and an environment, and its resource a resource id")
	// ErrNotAssigned is a deployment cm has given no generated domain yet, or a proxy no
	// SRV id.
	ErrNotAssigned = errors.New("cm: nothing is assigned to it yet")
)

// Generated is each deployment's generated domain, as whichever cm node answers
// says.
type Generated struct{ *conns }

// Assign is the deployment's generated domain, made on the first ask.
func (g *Generated) Assign(ctx context.Context, d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
	return ask(ctx, g.conns, d, cmv1connect.NewGeneratedDomainServiceClient, cmv1connect.GeneratedDomainServiceClient.Assign, assignments)
}

// Get is the deployment's generated domain; ErrNotAssigned before one is made.
func (g *Generated) Get(ctx context.Context, d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
	return ask(ctx, g.conns, d, cmv1connect.NewGeneratedDomainServiceClient, cmv1connect.GeneratedDomainServiceClient.Get, assignments)
}

// Srv is the SRV id of each proxy resource of a deployment, as whichever cm node
// answers says.
type Srv struct{ *conns }

// Assign is the proxy's SRV id, made on the first ask.
func (s *Srv) Assign(ctx context.Context, r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
	return ask(ctx, s.conns, r, cmv1connect.NewSrvServiceClient, cmv1connect.SrvServiceClient.Assign, assignments)
}

// Get is the proxy's SRV id; ErrNotAssigned before one is made.
func (s *Srv) Get(ctx context.Context, r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
	return ask(ctx, s.conns, r, cmv1connect.NewSrvServiceClient, cmv1connect.SrvServiceClient.Get, assignments)
}

// refusals is what a cm node's refusal of a call means: a request it cannot read,
// and nothing there to answer.
type refusals struct{ invalid, missing error }

var assignments = refusals{invalid: ErrBadDeployment, missing: ErrNotAssigned}

// ask is msg asked of each cm node found until one answers it, waiting for a cm node
// to reach as untilReached does.
func ask[C, Req, Res any](
	ctx context.Context, c *conns, msg *Req,
	client func(connect.HTTPClient, string, ...connect.ClientOption) C,
	call func(C, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
	refused refusals,
) (*Res, error) {
	var answer *Res
	err := untilReached(ctx, c.node, func() (bool, error) {
		targets := found(c.node)
		if len(targets) == 0 {
			return false, ErrNoPeers
		}
		var (
			errs    []error
			reached bool
		)
		for _, p := range targets {
			conn, err := c.to(p)
			if err == nil {
				var res *connect.Response[Res]
				if res, err = call(client(conn.HTTP(), conn.URL(), codec.Option()), ctx, connect.NewRequest(msg)); err == nil {
					answer = res.Msg
					return true, nil
				}
				switch connect.CodeOf(err) {
				case connect.CodeInvalidArgument:
					return true, fmt.Errorf("%w: %s", refused.invalid, messageOf(err))
				case connect.CodeNotFound:
					return true, fmt.Errorf("%w: %s", refused.missing, messageOf(err))
				}
			}
			reached = reached || !rpc.Unreached(err)
			errs = append(errs, fmt.Errorf("%s: %w", p, err))
		}
		return reached, errors.Join(errs...)
	})
	return answer, err
}

// messageOf is what a cm node said, without the code connect prefixes it with.
func messageOf(err error) string {
	var refused *connect.Error
	if errors.As(err, &refused) {
		return refused.Message()
	}
	return err.Error()
}
