package forge

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/rendezvous"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/plm/plmtest"
)

// watching is a harness whose one link, testRepoKey in testProject, is proven.
func watching(t *testing.T, cfg Config) *harness {
	t.Helper()
	h := newHarness(t, cfg)
	require.NoError(t, h.links.Prove(t.Context(), testProject, testRepoKey))
	return h
}

// refusedKey is how the host turns a deploy key away over ssh.
var refusedKey = errors.New("ssh: handshake failed: ssh: unable to authenticate, attempted methods [none publickey], no supported methods remain")

func TestAProvenLinksHeadsAreHandedToPLMAsTheyMove(t *testing.T) {
	h := watching(t, Config{})
	h.queue.Fail(connect.NewError(connect.CodeFailedPrecondition, errors.New("outside this cloud's tenancy")))
	h.reader.set(testRepoKey, "refs/heads/main", headA, "refs/heads/dev", headA)
	state := map[link]*watched{}
	w := func() *watched { return state[link{testProject, testRepoKey}] }

	// THE FIRST READ HANDS EVERY HEAD: nothing says which plm has, and a head it
	// built is the same job. One plm refuses for good is not handed again.
	h.round(t.Context(), state)
	require.Equal(t, []plmtest.Push{{Repository: testRepoKey, Ref: "refs/heads/main", Commit: headA}, {Repository: testRepoKey, Ref: "refs/heads/dev", Commit: headA}}, h.pushed())
	require.Equal(t, []string{testRepoKey + " " + testKey}, h.reader.reads())
	require.Contains(t, h.logs.joined(), "plm builds no "+testRepoKey+" refs/heads/dev")
	h.queue.Fail(nil)
	require.Equal(t, DefaultHeadsEvery, w().every)

	h.round(t.Context(), state)
	require.Len(t, h.reader.reads(), 1, "a link is read again only once its wait is over")

	// A QUIET REPOSITORY IS READ LESS OFTEN, the wait doubling up to the ceiling.
	for _, want := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		h.clock.advance(w().every)
		h.round(t.Context(), state)
		require.Equal(t, want, w().every)
	}
	require.Len(t, h.pushed(), 2, "and nothing that did not move is handed again")

	// A HEAD THAT MOVED IS HANDED, alone, and the repository is read soon again.
	h.reader.set(testRepoKey, "refs/heads/main", headB, "refs/heads/dev", headA)
	h.clock.advance(w().every)
	h.round(t.Context(), state)
	require.Equal(t, plmtest.Push{Repository: testRepoKey, Ref: "refs/heads/main", Commit: headB}, h.pushed()[2])
	require.Len(t, h.pushed(), 3)
	require.Equal(t, DefaultHeadsEvery, w().every)

	// A branch gone is forgotten, so one pushed again under its name is handed.
	h.reader.set(testRepoKey, "refs/heads/main", headB)
	h.clock.advance(w().every)
	h.round(t.Context(), state)
	require.NotContains(t, w().heads, "refs/heads/dev")
}

func TestAHeadPLMCouldNotTakeIsHandedAgain(t *testing.T) {
	h := watching(t, Config{})
	h.reader.set(testRepoKey, "refs/heads/main", headA)
	h.queue.Fail(connect.NewError(connect.CodeUnavailable, errors.New("no plm node")))
	state := map[link]*watched{}
	h.round(t.Context(), state)
	require.Contains(t, h.logs.joined(), "plm took no "+testRepoKey+" refs/heads/main "+headA+" yet")
	h.queue.Fail(nil)

	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Len(t, h.pushed(), 2, "handed again once plm could take it")

	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Len(t, h.pushed(), 2, "and not again after")
}

func TestAKeyTheHostRefusesIsSaidToAuthAndSoIsOneThatReadsAgain(t *testing.T) {
	h := watching(t, Config{})
	h.reader.fail(refusedKey)
	state := map[link]*watched{}

	h.round(t.Context(), state)
	require.True(t, h.links.KeyRefused(testProject, testRepoKey))
	require.Contains(t, h.logs.joined(), testRepoKey+" refuses the deploy key of "+testProject)
	require.Empty(t, h.pushed())

	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Equal(t, []bool{true}, h.links.KeyReads(), "said once: auth already has it refused")

	h.reader.fail(nil)
	h.reader.set(testRepoKey, "refs/heads/main", headA)
	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.False(t, h.links.KeyRefused(testProject, testRepoKey))
	require.Equal(t, []bool{true, false}, h.links.KeyReads())
	require.Equal(t, []plmtest.Push{{Repository: testRepoKey, Ref: "refs/heads/main", Commit: headA}}, h.pushed())

	// What auth could not be told is told on a later read.
	h.links.FailOn(authmock.AskKeyRead, authDown)
	h.reader.fail(refusedKey)
	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Contains(t, h.logs.joined(), "telling auth "+testRepoKey+"'s key in "+testProject+" refused=true: unavailable: down")
	h.links.FailOn(authmock.AskKeyRead, nil)
	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.True(t, h.links.KeyRefused(testProject, testRepoKey))
}

func TestAHostOutOfReachRefusedNoKey(t *testing.T) {
	h := watching(t, Config{})
	h.reader.fail(errors.New("dial tcp: connection refused"))
	state := map[link]*watched{}
	h.round(t.Context(), state)
	require.False(t, h.links.KeyRefused(testProject, testRepoKey))
	require.Contains(t, h.logs.joined(), "heads: reading "+testRepoKey+": dial tcp: connection refused")
	require.Equal(t, 2*DefaultHeadsEvery, state[link{testProject, testRepoKey}].every, "and it is read later")
}

func TestEachRepositoryIsReadByOneForgeNode(t *testing.T) {
	links := authmock.NewLinks()
	var repos []string
	for i := range 48 {
		repo := fmt.Sprintf("github.com/acme/r%02d", i)
		repos = append(repos, repo)
		links.Link(testProject, repo)
		links.KeepDeployKey(testProject, repo, testKey)
	}
	links.Pending("p-pending", "github.com/acme/pending")
	links.KeepDeployKey("p-pending", "github.com/acme/pending", testKey)
	h := newHarnessOver(t, Config{HeadsReaders: 3}, links)
	self := h.door.network.Self()
	held := func(network []rendezvous.Peer) (mine, theirs []string) {
		for _, repo := range repos {
			if rendezvous.Holds(repo, network, 1, self) {
				mine = append(mine, repo)
			} else {
				theirs = append(theirs, repo)
			}
		}
		return mine, theirs
	}

	// THE FORGE NODES DISCOVERY FINDS share the reads, each repository read by one.
	one, two := h.forgeNode(t), h.forgeNode(t)
	mine, theirs := held(h.peers(t, 3))
	require.NotEmpty(t, mine)
	require.NotEmpty(t, theirs)
	state := map[link]*watched{}
	h.round(t.Context(), state)
	var read []string
	for _, r := range h.reader.reads() {
		repo, _, _ := strings.Cut(r, " ")
		read = append(read, repo)
	}
	require.ElementsMatch(t, mine, read, "every repository this node reads, and none another does, nor a pending link's")
	require.Len(t, state, len(mine))

	// A node that reads alone takes them all; one that is no longer the reader of a
	// repository forgets it.
	one.Close()
	two.Close()
	h.peers(t, 1)
	h.round(t.Context(), state)
	require.Len(t, state, len(repos))
	h.forgeNode(t)
	h.forgeNode(t)
	mine, _ = held(h.peers(t, 3))
	h.round(t.Context(), state)
	require.Len(t, state, len(mine))
}

func TestALinkWithNoKeyToReadWithIsNotRead(t *testing.T) {
	links := authmock.NewLinks()
	links.Link(testProject, "github.com/acme/keyless", "review.example/acme/gerrit")
	links.KeepHookSecret(testProject, "review.example/acme/gerrit", &authv1.LinkHookSecret{Secret: []byte(testSecret)})
	links.KeepDeployKey(testProject, "review.example/acme/gerrit", "")
	h := newHarnessOver(t, Config{}, links)
	h.round(t.Context(), map[link]*watched{})
	require.Empty(t, h.reader.reads(), "no deploy key, or an empty one (a host with no deploy keys)")
	require.Empty(t, links.HookSecretsAsked(), "reading heads needs no hook secret")
}

func TestWhatCannotBeAskedIsLogged(t *testing.T) {
	h := watching(t, Config{})
	h.links.FailOn(authmock.AskDeployKey, authDown)
	h.round(t.Context(), map[link]*watched{})
	require.Contains(t, h.logs.joined(), "heads: reading "+testRepoKey+"'s deploy key in "+testProject+": unavailable: down")

	links := authmock.NewLinks()
	links.Link(testProject, "not a repository")
	links.KeepDeployKey(testProject, "not a repository", testKey)
	h = newHarnessOver(t, Config{}, links)
	h.round(t.Context(), map[link]*watched{})
	require.Contains(t, h.logs.joined(), `heads: "not a repository" names no repository`)

	links.Fail(authDown)
	h.round(t.Context(), map[link]*watched{})
	require.Contains(t, h.logs.joined(), "heads: listing the links: unavailable: down")
	require.Len(t, h.reader.reads(), 0)
}

func TestTheHeadsAreReadUntilForgeStops(t *testing.T) {
	h := watching(t, Config{HeadsEvery: time.Millisecond})
	h.reader.set(testRepoKey, "refs/heads/main", headA)
	h.run(t.Context())
	t.Cleanup(h.stop)
	require.Eventually(t, func() bool {
		h.clock.advance(time.Hour)
		return len(h.reader.reads()) >= 3
	}, 10*time.Second, time.Millisecond)
	h.stop()
}
