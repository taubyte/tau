package mock

import (
	"errors"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// The mock lists every project it was told of, linked or named, as auth lists every
// org's projects for an operator, and refuses the listing as it refuses its other calls.
func TestTheMockListsEveryProjectItWasToldOf(t *testing.T) {
	l := NewLinks()
	l.Link("p2", "github.com/acme/blog")
	l.Name("p1", "acme", "shop")
	l.Link("p1", "github.com/acme/shop")
	_, h := authv1connect.NewLinkServiceHandler(linkService{l}, codec.Option())
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := authv1connect.NewLinkServiceClient(srv.Client(), srv.URL, codec.Option())

	got, err := c.Projects(t.Context(), connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.NoError(t, err)
	var listed []string
	for _, p := range got.Msg.GetProjects() {
		listed = append(listed, p.GetId()+" "+p.GetOrg()+"/"+p.GetName())
	}
	require.Equal(t, []string{"p1 acme/shop", "p2 /"}, listed, "in the order of their ids, a project never named without a name")

	l.FailOn(AskProjects, connect.NewError(connect.CodeUnavailable, errors.New("down")))
	_, err = c.Projects(t.Context(), connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	l.FailOn(AskProjects, nil)
	_, err = c.Projects(t.Context(), connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.NoError(t, err)
}
