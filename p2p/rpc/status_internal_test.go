package rpc

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	echov1 "github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1"
	"github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1/echov1connect"
)

// statusOnly answers every call with its status and a body that names no code.
type statusOnly int

func (s statusOnly) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "no", int(s))
}

// AN ERROR ANSWER'S STATUS IS GIVEN CONNECT'S CODE: for each status, statusCode is
// what connect itself reports for an error answer whose body came whole and names no
// code, read bare and through this package's transport.
func TestAnErrorAnswersStatusIsGivenConnectsCode(t *testing.T) {
	statuses := []int{
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound,
		http.StatusRequestTimeout, http.StatusConflict, http.StatusPreconditionFailed,
		http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusNotImplemented,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
	}
	bare := &http.Client{}
	ours := &http.Client{Transport: refusals{&http.Transport{}}}
	for _, status := range statuses {
		srv := httptest.NewServer(statusOnly(status))
		for _, c := range []*http.Client{bare, ours} {
			_, err := echov1connect.NewEchoServiceClient(c, srv.URL).Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{}))
			require.Equal(t, statusCode(status), connect.CodeOf(err), "status %d: %v", status, err)
			require.False(t, Lost(err), "status %d: an answer that came whole was lost", status)
		}
		srv.Close()
	}
	bare.CloseIdleConnections()
	ours.CloseIdleConnections()
}
