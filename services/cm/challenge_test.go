package cm

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	pkgcache "github.com/taubyte/tau/pkg/cache"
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

// answerAgain is what s answers a challenge for host and token with, asked again
// while the answer is one its caller sends again: a node whose copy has not heard of
// one asks the leader, over the network.
func answerAgain(t *testing.T, s *Store, host, token string) (string, error) {
	t.Helper()
	return rpctest.Again(t, func() (string, error) { return answerOf(t, s, challengeFor(host, token)) })
}

// hearing is a follower whose copy of the open challenges hears the leader's, the
// first cm node's: pubsub links their nodes. pubsub does not open again a stream to
// a peer the network refused while the two stay connected, so a follower the network
// faulted before they linked is left, and another started.
func (f *fleet) hearing(t *testing.T) *Store {
	t.Helper()
	topic := pkgcache.Topic(cmclient.Protocol)
	for i := 1; ; i = len(f.nodes) - 1 {
		leader, follower := f.cms[0], f.cms[i]
		if within(10*time.Second, func() bool {
			return slices.Contains(leader.Messaging().ListPeers(topic), follower.ID()) &&
				slices.Contains(follower.Messaging().ListPeers(topic), leader.ID())
		}) {
			return f.nodes[i]
		}
		require.NotZero(t, f.mn.Faulted(leader.ID(), follower.ID()), "the leader's copy and the follower's never linked")
		f.add(t)
	}
}

// A CA's HTTP-01 request is answered by whichever cm node a gateway asks, only for a
// challenge cm holds open, and only for the host it was opened for.
func TestAnHTTP01ChallengeIsAnsweredByAnyCMNodeOnlyWhileItIsOpen(t *testing.T) {
	f := newFleet(t, 2, false)
	leader, follower := f.nodes[0], f.hearing(t)
	ctx := t.Context()
	const host = "www.example.com"
	gateway := f.client(t)
	challenge := func(token string) (string, error) {
		return rpctest.Again(t, func() (string, error) { return gateway.Challenge(ctx, host, token) })
	}

	_, err := challenge("tok")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer, "nothing is open")

	// OPENED BY THE NODE THAT ORDERS, it is answered by every cm node: the other
	// one from its own copy, once the opening reached it. An opening the network
	// lost on its way reaches that copy only at its next resync, a minute on, so one
	// is opened under another token until an opening the network left alone has.
	var tok string
	for i := 0; ; i++ {
		tok = fmt.Sprintf("tok%d", i)
		faults := f.mn.Faulted(leader.host.ID(), follower.host.ID())
		require.NoError(t, leader.challenges.PresentHTTP(ctx, host, tok, tok+".thumb"))
		heard := within(10*time.Second, func() bool {
			answer, err := answerOf(t, follower, raftsql.Sent(&cmv1.ChallengeRequest{Host: host, Token: tok}))
			return err == nil && answer == tok+".thumb"
		})
		if heard {
			break
		}
		require.NotEqual(t, faults, f.mn.Faulted(leader.host.ID(), follower.host.ID()), "the other node's copy never held it")
	}
	for _, s := range f.nodes {
		answer, err := answerAgain(t, s, "WWW.Example.com.", tok)
		require.NoError(t, err)
		require.Equal(t, tok+".thumb", answer)
	}
	answer, err := challenge(tok)
	require.NoError(t, err)
	require.Equal(t, tok+".thumb", answer)

	// ANOTHER HOST OR ANOTHER TOKEN is not open, on any node.
	for _, s := range f.nodes {
		_, err = answerAgain(t, s, "api.example.com", tok)
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	}
	_, err = challenge("other")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer)

	// A NODE WHOSE COPY HAS NOT HEARD OF ONE asks the node leading cm's database,
	// which opened it, and only once.
	lagging := &Store{cfg: follower.cfg, host: follower.host, group: follower.group, challenges: f.copyOn(t, servicetest.New(t, peertest.Net(t)))}
	require.NoError(t, leader.challenges.PresentHTTP(ctx, host, "late", "late.thumb"))
	_, err = lagging.challenges.Answer(ctx, host, "late")
	require.ErrorIs(t, err, cmclient.ErrNoAnswer)
	answer, err = answerAgain(t, lagging, host, "late")
	require.NoError(t, err)
	require.Equal(t, "late.thumb", answer)
	_, err = answerOf(t, lagging, raftsql.Sent(&cmv1.ChallengeRequest{Host: host, Token: "late"}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "one already sent on is not sent again")
	_, err = answerOf(t, leader, challengeFor(host, "never"))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the leader asks no one")

	// WITHDRAWN once the CA decided, it is answered nowhere.
	require.NoError(t, leader.challenges.CleanUpHTTP(ctx, host, "late"))
	_, err = answerAgain(t, lagging, host, "late")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// A NODE THAT CANNOT REACH THE LEADER has not said no.
	lost := &Store{cfg: follower.cfg, host: follower.host, group: lostLeader{f.db.Group()}, challenges: lagging.challenges}
	_, err = answerOf(t, lost, challengeFor(host, "late"))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}
