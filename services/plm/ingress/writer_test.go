package ingress

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
)

// A caller hanging up mid-listing is ordinary, so write failures are a path.

// breakingWriter is an http.ResponseWriter whose Write fails from the nth call
// on — a client that went away.
type breakingWriter struct {
	*httptest.ResponseRecorder
	after int
	calls int
}

func (b *breakingWriter) Write(p []byte) (int, error) {
	b.calls++
	if b.calls > b.after {
		return 0, errors.New("connection reset by peer")
	}
	return b.ResponseRecorder.Write(p)
}

func TestAListStopsWhenTheCallerGoesAway(t *testing.T) {
	for _, after := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("after %d writes", after), func(t *testing.T) {
			h := newHarness(t, Config{})
			emitted := 0
			h.jobs.list = func(_ string, emit func(string) error) error {
				for _, id := range []string{"a", "b", "c", "d"} {
					if err := emit(id); err != nil {
						return err
					}
					emitted++
				}
				return nil
			}

			rpc.Retry{}.Do(t.Context(), func() error {
				w := &breakingWriter{ResponseRecorder: httptest.NewRecorder(), after: after}
				h.Handler().ServeHTTP(w, authed(http.MethodGet, "/jobs/"+testProject, testToken))
				if w.Code == http.StatusServiceUnavailable {
					return errComeBack
				}
				return nil
			})

			require.Less(t, emitted, 4, "the listing stopped rather than running to the end")
			require.Contains(t, h.logs.joined(), "connection reset")
		})
	}
}

func TestAJobThatCannotBeEncodedIsNotHalfWritten(t *testing.T) {
	h := newHarness(t, Config{})
	h.jobs.get = func(id string) (*plmv1.Job, error) {
		return &plmv1.Job{Id: id, RepositoryKey: testRepoKey, Ref: "refs/heads/\xff", ProjectId: testProject}, nil
	}

	w := h.answer(t, authed(http.MethodGet, "/job/"+testJobID, testToken))

	require.Equal(t, http.StatusBadGateway, w.Code)
	require.NotContains(t, bodyOf(t, w), "refs/heads")
	require.Contains(t, h.logs.joined(), "encoding job")
}
