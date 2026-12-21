package cm

import (
	"context"

	"connectrpc.com/connect"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// settings is cm's settings service: the region's settings src answers.
type settings struct{ src cmclient.Source }

var _ cmv1connect.SettingsServiceHandler = settings{}

func (h settings) Current(ctx context.Context, _ *connect.Request[cmv1.Empty]) (*connect.Response[cmv1.Settings], error) {
	s, err := h.src.Settings(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	return connect.NewResponse(s.Wire()), nil
}
