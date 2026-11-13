package instance

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
)

// answering is a public service that says its name.
type answering string

func (a answering) Public() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(a)) })
}

func nodeRunning(running ...service.Running) *Instance {
	return &Instance{cfg: Config{Cloud: "Example.com"}, running: running}
}

func served(t *testing.T, h http.Handler, host string) (int, string) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	r.Host = host
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// The node's HTTP routes <name>.tau.<cloud> to the public service it runs under
// that name, whatever the case, port or trailing dot, and nothing else to it.
func TestTheNodesHTTPRoutesAServiceByItsHostName(t *testing.T) {
	n := nodeRunning(service.Running{Name: "auth", Service: answering("auth")}, service.Running{Name: "store", Service: "not public"})
	h := n.Handler()
	require.NotNil(t, h)

	for _, host := range []string{"auth.tau.example.com", "AUTH.tau.Example.com:443", "auth.tau.example.com."} {
		code, body := served(t, h, host)
		require.Equal(t, http.StatusOK, code, host)
		require.Equal(t, "auth", body, host)
	}
	for _, host := range []string{"plm.tau.example.com", "store.tau.example.com", "auth.example.com", "x.auth.tau.example.com", "tau.example.com"} {
		code, _ := served(t, h, host)
		require.Equal(t, http.StatusNotFound, code, host)
	}
}

// A node running no public service and no gateway serves nothing.
func TestANodeWithNothingPublicHasNoHTTP(t *testing.T) {
	require.Nil(t, nodeRunning(service.Running{Name: "store", Service: "not public"}).Handler())
}

// A composer serving each public service on its own address finds them by name.
func TestPublicsNamesEachPublicService(t *testing.T) {
	n := nodeRunning(service.Running{Name: "auth", Service: answering("auth")}, service.Running{Service: answering("unnamed")}, service.Running{Name: "store", Service: "x"})
	got := n.Publics()
	require.Len(t, got, 1)
	_, body := served(t, got["auth"], "anything")
	require.Equal(t, "auth", body)
}
