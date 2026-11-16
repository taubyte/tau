package forge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/rendezvous"
	authmock "github.com/taubyte/tau/services/auth/mock"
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
	h.queue.enqueue = buildsMain
	h.reader.set(testRepoKey, "refs/heads/main", headA, "refs/heads/dev", headA)
	state := map[link]*watched{}
	w := func() *watched { return state[link{testProject, testRepoKey}] }

	// THE FIRST READ HANDS EVERY HEAD: nothing says which plm has, and a head it
	// built is the same job. One plm builds nothing for is not handed again.
	h.round(t.Context(), state)
	require.Equal(t, []enqueued{{testRepoKey, "refs/heads/main", headA}, {testRepoKey, "refs/heads/dev", headA}}, h.queue.enqueues())
	require.Equal(t, []string{testRepoKey + " " + testKey}, h.reader.reads())
	require.Contains(t, h.logs.joined(), "plm builds no "+testRepoKey+" refs/heads/dev")
	require.Equal(t, DefaultHeadsEvery, w().every)

	h.round(t.Context(), state)
	require.Len(t, h.reader.reads(), 1, "a link is read again only once its wait is over")

	// A QUIET REPOSITORY IS READ LESS OFTEN, the wait doubling up to the ceiling.
	for _, want := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
		h.clock.advance(w().every)
		h.round(t.Context(), state)
		require.Equal(t, want, w().every)
	}
	require.Len(t, h.queue.enqueues(), 2, "and nothing that did not move is handed again")

	// A HEAD THAT MOVED IS HANDED, alone, and the repository is read soon again.
	h.reader.set(testRepoKey, "refs/heads/main", headB, "refs/heads/dev", headA)
	h.clock.advance(w().every)
	h.round(t.Context(), state)
	require.Equal(t, enqueued{testRepoKey, "refs/heads/main", headB}, h.queue.enqueues()[2])
	require.Len(t, h.queue.enqueues(), 3)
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
	var calls int
	h.queue.enqueue = func(string, string, string) (string, error) {
		if calls++; calls == 1 {
			return "", connect.NewError(connect.CodeUnavailable, errors.New("no plm node"))
		}
		return testJobID, nil
	}
	state := map[link]*watched{}
	h.round(t.Context(), state)
	require.Contains(t, h.logs.joined(), "plm took no "+testRepoKey+" refs/heads/main "+headA+" yet")

	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Len(t, h.queue.enqueues(), 2, "handed again once plm could take it")

	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Len(t, h.queue.enqueues(), 2, "and not again after")
}

// keyReads is auth's links, counting the writes saying whether a key reads, failing
// each with err.
type keyReads struct {
	*authmock.Links
	mu     sync.Mutex
	writes []bool
	err    error
}

func (k *keyReads) KeyRead(ctx context.Context, project, repository string, refused bool) error {
	k.mu.Lock()
	k.writes = append(k.writes, refused)
	err := k.err
	k.mu.Unlock()
	if err != nil {
		return err
	}
	return k.Links.KeyRead(ctx, project, repository, refused)
}

func (k *keyReads) written() []bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]bool(nil), k.writes...)
}

func TestAKeyTheHostRefusesIsSaidToAuthAndSoIsOneThatReadsAgain(t *testing.T) {
	h := watching(t, Config{})
	keys := &keyReads{Links: h.links}
	h.door.links = keys
	h.reader.fail(refusedKey)
	state := map[link]*watched{}

	h.round(t.Context(), state)
	require.True(t, h.links.KeyRefused(testProject, testRepoKey))
	require.Contains(t, h.logs.joined(), testRepoKey+" refuses the deploy key of "+testProject)
	require.Empty(t, h.queue.enqueues())

	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Equal(t, []bool{true}, keys.written(), "said once: auth already has it refused")

	h.reader.fail(nil)
	h.reader.set(testRepoKey, "refs/heads/main", headA)
	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.False(t, h.links.KeyRefused(testProject, testRepoKey))
	require.Equal(t, []bool{true, false}, keys.written())
	require.Equal(t, []enqueued{{testRepoKey, "refs/heads/main", headA}}, h.queue.enqueues())

	// What auth could not be told is told on a later read.
	keys.err = errDown
	h.reader.fail(refusedKey)
	h.clock.advance(time.Hour)
	h.round(t.Context(), state)
	require.Contains(t, h.logs.joined(), "telling auth "+testRepoKey+"'s key in "+testProject+" refused=true: down")
	keys.err = nil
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
	network := networkOf{"self", "other-1", "other-2"}
	links := authmock.NewLinks()
	var mine, theirs []string
	for i := range 24 {
		repo := fmt.Sprintf("github.com/acme/r%02d", i)
		links.Link(testProject, repo)
		links.Keep(testProject, repo, &authv1.LinkCredentials{DeployKey: testKey})
		if rendezvous.Holds(repo, network.Peers(), 1, "self") {
			mine = append(mine, repo)
		} else {
			theirs = append(theirs, repo)
		}
	}
	require.NotEmpty(t, mine)
	require.NotEmpty(t, theirs)
	links.Pending("p-pending", "github.com/acme/pending")
	links.Keep("p-pending", "github.com/acme/pending", &authv1.LinkCredentials{DeployKey: testKey})

	h := newHarness(t, Config{HeadsReaders: 3})
	h.door.links, h.door.network = links, network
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
	h.door.network = networkOf{"self"}
	h.round(t.Context(), state)
	require.Len(t, state, 24)
	h.door.network = networkOf{"self", "other-1", "other-2"}
	h.round(t.Context(), state)
	require.Len(t, state, len(mine))
}

func TestALinkWithNoKeyToReadWithIsNotRead(t *testing.T) {
	links := authmock.NewLinks()
	links.Link(testProject, "github.com/acme/keyless", "review.example/acme/gerrit")
	links.Keep(testProject, "review.example/acme/gerrit", &authv1.LinkCredentials{HookSecret: []byte(testSecret)})
	h := newHarness(t, Config{})
	h.door.links = links
	h.round(t.Context(), map[link]*watched{})
	require.Empty(t, h.reader.reads(), "no credentials, or none but a hook secret (a host with no deploy keys)")
}

// credentialsFail is auth's links whose credentials cannot be read.
type credentialsFail struct{ *authmock.Links }

func (credentialsFail) Of(context.Context, string, string) (*authv1.LinkCredentials, error) {
	return nil, errDown
}

func TestWhatCannotBeAskedIsLogged(t *testing.T) {
	h := watching(t, Config{})
	h.door.links = credentialsFail{h.links}
	h.round(t.Context(), map[link]*watched{})
	require.Contains(t, h.logs.joined(), "heads: reading "+testRepoKey+"'s deploy key in "+testProject+": down")

	links := authmock.NewLinks()
	links.Link(testProject, "not a repository")
	links.Keep(testProject, "not a repository", &authv1.LinkCredentials{DeployKey: testKey})
	h.door.links = links
	h.round(t.Context(), map[link]*watched{})
	require.Contains(t, h.logs.joined(), `heads: "not a repository" names no repository`)

	links.Fail(errDown)
	h.round(t.Context(), map[link]*watched{})
	require.Contains(t, h.logs.joined(), "heads: listing the links: down")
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
