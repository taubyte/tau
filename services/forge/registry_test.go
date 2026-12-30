package forge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	githost "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/services/plm/plmtest"
)

// The whole route with real signatures from each git host's shape, through the
// real handler.

const commit = "1111111111111111111111111111111111111111"

func TestEveryGitHostsDeliveriesReachTheSameRoute(t *testing.T) {
	for _, shape := range []fake.Shape{fake.GitHubLike, fake.GitLabLike, fake.GiteaLike, fake.BitbucketLike} {
		t.Run(shape.Host, func(t *testing.T) { untilIntact(t, with(Config{}), deliveredFrom(shape)) })
	}
}

// deliveredFrom is every delivery a git host of shape makes, through the door.
func deliveredFrom(shape fake.Shape) func(t *testing.T, h *harness, faulted func() bool) {
	return func(t *testing.T, h *harness, faulted func() bool) {
		f := fake.New(shape)
		reg, err := f.Registry(githost.Policy{})
		require.NoError(t, err)

		secret, err := githost.NewSecret()
		require.NoError(t, err)
		sig, ok := f.Driver().(githost.Signatures)
		require.True(t, ok)
		key := f.Keys().Writable
		hook := githost.Hook{Key: key, Handle: "7", Scheme: sig.Scheme(), Secret: secret}
		adminSecret, err := githost.NewSecret()
		require.NoError(t, err)
		adminHook := githost.Hook{Key: f.Keys().Admin, Handle: "8", Scheme: sig.Scheme(), Secret: adminSecret}

		// TWO REPOSITORIES, each under its own secret, the pushed one second, so
		// the delivery is verified by trying them in turn.
		h.links.Unlink(testProject, testRepoKey)
		h.links.Link(testProject, f.Keys().Admin.String(), key.String())
		keep(h.links, testProject, f.Keys().Admin.String(), string(adminSecret.Expose()))
		keep(h.links, testProject, key.String(), string(secret.Expose()))
		h.door.deliveries = registry{reg}

		post := func(d githost.Delivery, tamper bool) *httptest.ResponseRecorder {
			body := d.Body
			if tamper {
				body = bytes.Replace(body, []byte(commit), []byte(strings.Repeat("2", 40)), 1)
			}
			r := httptest.NewRequest(http.MethodPost, "/hook/"+testProject, bytes.NewReader(body))
			r.Header = d.Header.Clone()
			r.Header.Set("Content-Type", "application/json")
			return h.answer(t, r)
		}

		// a genuine push is queued, for the hook's own repository
		push, err := f.Delivery(hook, "refs/heads/main", commit)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, post(push, false).Code)
		pushed := plmtest.Push{Repository: key.String(), Ref: "refs/heads/main", Commit: commit}
		h.handed(t, faulted, pushed)

		// the same bytes changed after signing do not verify
		require.Equal(t, http.StatusNotFound, post(push, true).Code)

		// a genuine signature speaking for another repository does not verify
		other, err := repokey.Parse("https://" + shape.Host + "/someone/else")
		require.NoError(t, err)
		foreign, err := f.DeliveryFor(hook, other, "refs/heads/main", commit)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, post(foreign, false).Code)

		// one repository's secret does not sign a push to its sibling
		crossed, err := f.DeliveryFor(adminHook, key, "refs/heads/main", commit)
		require.NoError(t, err)
		require.Equal(t, http.StatusNotFound, post(crossed, false).Code)

		// the sibling's own push verifies under its own secret
		sibling, err := f.Delivery(adminHook, "refs/heads/main", commit)
		require.NoError(t, err)
		require.Equal(t, http.StatusAccepted, post(sibling, false).Code)

		// a genuine ping is accepted and costs no build
		ping, err := f.NonPushDelivery(hook)
		require.NoError(t, err)
		w := post(ping, false)
		require.Equal(t, http.StatusAccepted, w.Code)
		require.Equal(t, "not a push event", w.Header().Get("X-Build-Ignored"))

		// a genuine deletion is accepted and costs no build
		gone, err := f.Delivery(hook, "refs/heads/main", strings.Repeat("0", 40))
		require.NoError(t, err)
		w = post(gone, false)
		require.Equal(t, http.StatusAccepted, w.Code)
		require.Equal(t, "ref deleted", w.Header().Get("X-Build-Ignored"))

		// only the two genuine pushes were queued
		h.handed(t, faulted, pushed, plmtest.Push{Repository: f.Keys().Admin.String(), Ref: "refs/heads/main", Commit: commit})
	}
}

// A DELIVERY THAT VERIFIED NAMES ITS REPOSITORY WHATEVER IT WAS, which is how a
// ping proves its link.
func TestAGenuineDeliveryNamesTheRepositoryItWasSignedFor(t *testing.T) {
	f := fake.New(fake.GitHubLike)
	reg, err := f.Registry(githost.Policy{})
	require.NoError(t, err)
	secret, err := githost.NewSecret()
	require.NoError(t, err)
	key := f.Keys().Writable
	hook := githost.Hook{Key: key, Handle: "7", Scheme: githost.SchemeHubSHA256, Secret: secret}
	ping, err := f.NonPushDelivery(hook)
	require.NoError(t, err)

	got, err := registry{reg}.Verify(Hook{Repositories: []HookRepository{{Key: key.String(), Secret: secret.Expose()}}}, ping.Header, ping.Body)
	require.ErrorIs(t, err, ErrNotAPush)
	require.Equal(t, Push{Repository: key.String()}, got)
}

func TestAHookThisCloudCannotCheckIsNotAnUnverifiedDelivery(t *testing.T) {
	reg, err := fake.New(fake.GitHubLike).Registry(githost.Policy{})
	require.NoError(t, err)
	hosts := registry{reg}

	_, err = hosts.Verify(Hook{Repositories: []HookRepository{{Key: "codeberg.org/acme/pay", Secret: bytes.Repeat([]byte("k"), 32)}}}, http.Header{}, []byte("{}"))
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrUnverified)

	_, err = hosts.Verify(Hook{Repositories: []HookRepository{{Key: "not a key", Secret: []byte("k")}}}, http.Header{}, nil)
	require.ErrorContains(t, err, "names no repository")

	_, err = hosts.Verify(Hook{Repositories: []HookRepository{{Key: "github.com/acme/pay"}}}, http.Header{}, nil)
	require.ErrorIs(t, err, ErrUnverified, "a repository with no secret verifies nothing")

	_, err = hosts.Verify(Hook{Project: "p"}, http.Header{}, nil)
	require.ErrorContains(t, err, "no repositories")
}

func TestAGenuineButUnreadableDeliveryIsMalformed(t *testing.T) {
	f := fake.New(fake.GitHubLike)
	reg, err := f.Registry(githost.Policy{})
	require.NoError(t, err)

	secret, err := githost.NewSecret()
	require.NoError(t, err)
	body := []byte("{not json")
	header, err := githost.Sign(githost.SchemeHubSHA256, secret, body, "delivery-1", time.Now())
	require.NoError(t, err)
	header.Set("X-GitHub-Event", "push")

	got, err := registry{reg}.Verify(Hook{
		Repositories: []HookRepository{{Key: f.Keys().Writable.String(), Secret: secret.Expose()}},
	}, header, body)
	require.ErrorIs(t, err, ErrMalformed)
	require.Equal(t, f.Keys().Writable.String(), got.Repository)
}

// feed is a driver whose only interesting face is its push feed.
type feed struct {
	host     string
	claims   []githost.PushClaim
	heads    []githost.PushClaim
	headsErr error
}

func (f *feed) Host() string                  { return f.host }
func (f *feed) Addressable(repokey.Key) error { return nil }
func (f *feed) Bind(githost.Credential) (githost.Client, error) {
	return nil, errors.New("no client")
}

func (f *feed) StreamPushes(_ context.Context, ready func(), emit func(githost.PushClaim)) error {
	ready()
	for _, c := range f.claims {
		emit(c)
	}
	return errors.New("ended")
}

func (f *feed) Heads(context.Context, repokey.Key) ([]githost.PushClaim, error) {
	return f.heads, f.headsErr
}

func TestStreamsAreTheRegistrysFeedsAsPushes(t *testing.T) {
	const host = "review.example"
	key := repokey.Key{Host: host, Owner: "acme", Name: "app"}
	sha := strings.Repeat("a", 40)
	f := &feed{
		host: host,
		claims: []githost.PushClaim{
			{Repository: key, Ref: "refs/heads/main", Commit: sha},
			{Repository: key, Ref: "main", Commit: sha},
		},
		heads: []githost.PushClaim{{Repository: key, Ref: "refs/heads/main", Commit: sha}},
	}
	reg, err := githost.New(githost.Policy{}, githost.Binding{Host: host, Driver: f})
	require.NoError(t, err)
	hosts := registry{reg}
	require.Equal(t, []string{host}, hosts.Hosts())

	want := Push{Repository: key.String(), Ref: "refs/heads/main", Commit: sha}
	var got []Push
	var refused int
	err = hosts.Stream(t.Context(), host, func() {}, func(p Push, err error) {
		if err != nil {
			require.Equal(t, Push{}, p)
			refused++
			return
		}
		got = append(got, p)
	})
	require.EqualError(t, err, "ended")
	require.Equal(t, []Push{want}, got)
	require.Equal(t, 1, refused)

	heads, err := hosts.Heads(t.Context(), key.String())
	require.NoError(t, err)
	require.Equal(t, []Push{want}, heads)

	_, err = hosts.Heads(t.Context(), "::not a key")
	require.ErrorContains(t, err, "names no repository")
	f.headsErr = errors.New("down")
	_, err = hosts.Heads(t.Context(), key.String())
	require.ErrorContains(t, err, "down")
}
