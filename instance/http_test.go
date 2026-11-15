package instance

import (
	"crypto/tls"
	"errors"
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

// Certificate says which service answered the handshake.
func (a answering) Certificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return nil, errors.New(string(a) + " has no certificate")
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
	n := nodeRunning(service.Running{Name: service.Auth, Service: answering(service.Auth)}, service.Running{Name: "store", Service: "not public"})
	h := n.Handler()
	require.NotNil(t, h)

	for _, host := range []string{"auth.tau.example.com", "AUTH.tau.Example.com:443", "auth.tau.example.com."} {
		code, body := served(t, h, host)
		require.Equal(t, http.StatusOK, code, host)
		require.Equal(t, service.Auth, body, host)
	}
	for _, host := range []string{"plm.tau.example.com", "store.tau.example.com", "auth.example.com", "x.auth.tau.example.com", "tau.example.com"} {
		code, _ := served(t, h, host)
		require.Equal(t, http.StatusNotFound, code, host)
	}
}

// A handshake for <name>.tau.<cloud> is answered by the public service under that
// name, and one for any other name by nothing on a node with no front.
func TestAHandshakeForAServicesNameGoesToThatService(t *testing.T) {
	n := nodeRunning(service.Running{Name: service.Auth, Service: answering(service.Auth)})
	_, err := n.TLSConfig().GetCertificate(&tls.ClientHelloInfo{ServerName: "auth.tau.example.com"})
	require.ErrorContains(t, err, "auth has no certificate")
	_, err = n.TLSConfig().GetCertificate(&tls.ClientHelloInfo{ServerName: "elsewhere.example.com"})
	require.ErrorContains(t, err, "serves nothing at")
}

// A node running no public service and no gateway serves nothing.
func TestANodeWithNothingPublicHasNoHTTP(t *testing.T) {
	require.Nil(t, nodeRunning(service.Running{Name: "store", Service: "not public"}).Handler())
}

// A composer serving each public service on its own address finds them by name.
func TestPublicsNamesEachPublicService(t *testing.T) {
	n := nodeRunning(service.Running{Name: service.Auth, Service: answering(service.Auth)}, service.Running{Service: answering("unnamed")}, service.Running{Name: "store", Service: "x"})
	got := n.Publics()
	require.Len(t, got, 1)
	_, body := served(t, got[service.Auth], "anything")
	require.Equal(t, service.Auth, body)
}
