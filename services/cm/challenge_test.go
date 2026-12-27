package cm

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/raftsql"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// answerOf is what s answers req with.
func answerOf(t *testing.T, s *Store, req *connect.Request[cmv1.ChallengeRequest]) (string, error) {
	t.Helper()
	res, err := handler{s}.Challenge(t.Context(), req)
	if err != nil {
		return "", err
	}
	return res.Msg.GetKeyAuthorization(), nil
}

func challengeFor(host, token string) *connect.Request[cmv1.ChallengeRequest] {
	return connect.NewRequest(&cmv1.ChallengeRequest{Host: host, Token: token})
}

// A CA's HTTP-01 request is answered by whichever cm node a gateway asks, only for a
// challenge cm holds open, and only for the host it was opened for.
func TestAnHTTP01ChallengeIsAnsweredByAnyCMNodeOnlyWhileItIsOpen(t *testing.T) {
	f := newFleet(t, 2, false)
	leader, follower := f.nodes[0], f.nodes[1]
	ctx := t.Context()
	const host = "www.example.com"
	gateway := f.client(t)

	_, err := gateway.Challenge(ctx, host, "tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer, "nothing is open")

	// OPENED BY THE NODE THAT ORDERS, it is answered by every cm node: the other
	// one from its own copy, once the opening reached it.
	require.NoError(t, leader.challenges.PresentHTTP(ctx, host, "tok", "tok.thumb"))
	require.Eventually(t, func() bool {
		answer, err := answerOf(t, follower, raftsql.Sent(&cmv1.ChallengeRequest{Host: host, Token: "tok"}))
		return err == nil && answer == "tok.thumb"
	}, 10*time.Second, 20*time.Millisecond, "the other node's copy never held it")
	for _, s := range f.nodes {
		answer, err := answerOf(t, s, challengeFor("WWW.Example.com.", "tok"))
		require.NoError(t, err)
		require.Equal(t, "tok.thumb", answer)
	}
	answer, err := gateway.Challenge(ctx, host, "tok")
	require.NoError(t, err)
	require.Equal(t, "tok.thumb", answer)

	// ANOTHER HOST OR ANOTHER TOKEN is not open, on any node.
	for _, s := range f.nodes {
		_, err = answerOf(t, s, challengeFor("api.example.com", "tok"))
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	}
	_, err = gateway.Challenge(ctx, host, "other")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer)

	// A NODE WHOSE COPY HAS NOT HEARD OF ONE asks the node leading cm's database,
	// which opened it, and only once.
	lagging := &Store{cfg: follower.cfg, host: follower.host, group: follower.group, challenges: f.copyOn(t, servicetest.New(t, peertest.Net(t)))}
	require.NoError(t, leader.challenges.PresentHTTP(ctx, host, "late", "late.thumb"))
	_, err = lagging.challenges.Answer(ctx, host, "late")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer)
	answer, err = answerOf(t, lagging, challengeFor(host, "late"))
	require.NoError(t, err)
	require.Equal(t, "late.thumb", answer)
	_, err = answerOf(t, lagging, raftsql.Sent(&cmv1.ChallengeRequest{Host: host, Token: "late"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "one already sent on is not sent again")
	_, err = answerOf(t, leader, challengeFor(host, "never"))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the leader asks no one")

	// WITHDRAWN once the CA decided, it is answered nowhere.
	require.NoError(t, leader.challenges.CleanUpHTTP(ctx, host, "late"))
	_, err = answerOf(t, lagging, challengeFor(host, "late"))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// A NODE THAT CANNOT REACH THE LEADER has not said no.
	lost := &Store{cfg: follower.cfg, host: follower.host, group: lostLeader{f.db.Group()}, challenges: lagging.challenges}
	_, err = answerOf(t, lost, challengeFor(host, "late"))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}
