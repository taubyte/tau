//go:build dreaming

package dream

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/mesh"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/dns"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

// The cloud's own refusals, none of which needs a node running.

func TestAHandedNodeMakesOnlyWhatTauShips(t *testing.T) {
	s, err := (&Handed{}).New("no-such-service", nil)
	require.ErrorIs(t, err, service.ErrNotShipped)
	require.Nil(t, s)
}

func TestAServiceThatFailsToBeMadeIsOnlyItsError(t *testing.T) {
	failed := errors.New("refused")
	s, err := made[*dns.Service](nil, failed)
	require.ErrorIs(t, err, failed)
	require.True(t, s == nil, "a failed New is no service, not a typed nil")
}

func TestAForgottenNodeIsNoLongerServed(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: http.NotFoundHandler(), ReadHeaderTimeout: time.Second}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	d := &doors{servers: []*http.Server{srv}, addrs: map[string]net.Addr{service.Auth: l.Addr()}}

	u := &Cloud{}
	forget := u.ran("peer", &Node{}, d)
	require.Equal(t, l.Addr(), u.DoorAddr("peer", service.Auth))
	require.Nil(t, u.DoorAddr("peer", service.Control), "a service the node does not serve has no door")
	require.Nil(t, u.DoorAddr("elsewhere", service.Auth), "a peer running no node has no door")

	require.NoError(t, forget.Close())
	_, running := u.Node("peer")
	require.False(t, running)
	require.Nil(t, u.DoorAddr("peer", service.Auth))
	select {
	case err := <-served:
		require.ErrorIs(t, err, http.ErrServerClosed, "the door closed with its node")
	case <-time.After(10 * time.Second):
		t.Fatal("the door still serves after its node was forgotten")
	}

	require.NoError(t, forget.Close(), "forgetting a node twice forgets it once")
}

func TestACloudWithNoNodeRunningAuthAdmitsNothing(t *testing.T) {
	u := &Cloud{}
	_, err := u.Import(t.Context(), "shop", "github.com/dream/shop")
	require.ErrorContains(t, err, "no node runs auth")
	require.ErrorContains(t, u.Proven(t.Context(), "project", "github.com/dream/shop"), "no node runs auth")
	_, err = u.linksOf(t.Context(), "project", "github.com/dream/shop")
	require.ErrorContains(t, err, "no node runs auth")
}

// given is a way of building that hands back the outcomes it holds.
type given []Outcome

func (g given) build(context.Context, Push) ([]Outcome, error) { return g, nil }

func (given) Close() error { return nil }

func TestABuildWaitsForADeployOnlyWhenAnEnvironmentBuilt(t *testing.T) {
	push := Push{Repository: "github.com/dream/shop", Ref: "refs/heads/main", Commit: "c0ffee"}

	failed := Outcome{Project: "project", Environments: []*plmv1.Job{{Status: plmv1.JobStatus_JobStatusFailed, Environment: "main"}}}
	outs, err := (&Cloud{builds: given{failed}}).Build(t.Context(), push)
	require.NoError(t, err, "nothing built, so no deploy to wait for")
	require.Equal(t, []Outcome{failed}, outs)

	built := Outcome{Project: "project", Environments: []*plmv1.Job{{Status: plmv1.JobStatus_JobStatusSuccess, Environment: "main"}}}
	outs, err = (&Cloud{builds: given{built}}).Build(t.Context(), push)
	require.ErrorContains(t, err, "no node runs auth", "a deploy is waited for through the links auth keeps")
	require.Equal(t, []Outcome{built}, outs, "what was built comes back beside why its deploy was not awaited")
}

func TestABuildWithNoPLMToAskWaitsUntilItsContextEnds(t *testing.T) {
	m, err := mesh.New(t.Context(), t.Name())
	require.NoError(t, err)
	defer m.Close()
	b, err := (&Cloud{mesh: m}).queued()
	require.NoError(t, err)
	q := b.(*queued)
	push := Push{Repository: "github.com/dream/shop", Ref: "refs/heads/main", Commit: "c0ffee"}

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = q.build(ctx, push)
	require.ErrorIs(t, err, context.DeadlineExceeded, "no plm is Unavailable, asked again until the push is given up")

	ctx, cancel = context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = q.await(ctx, "job")
	require.ErrorIs(t, err, context.DeadlineExceeded, "a job no plm answers for is read again until it is given up")

	require.NoError(t, q.Close())
	_, err = q.await(t.Context(), "job")
	require.ErrorIs(t, err, plmclient.ErrClosed, "closed builds refuse rather than wait")
}
