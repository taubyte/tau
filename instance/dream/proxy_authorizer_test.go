//go:build dreaming && docker_integration

package dream_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/containers"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	cmclient "github.com/taubyte/tau/services/cm/client"
	storageService "github.com/taubyte/tau/services/storage"
)

// bouncerWASM is the proxy authorizer fixture: it refuses a connection to a proxy
// that says it speaks "mute", and lets anything else through.
func bouncerWASM(t *testing.T) []byte {
	t.Helper()
	code, err := os.ReadFile(filepath.Join("..", "..", "pkg", "invoke", "wasm", "fixtures", "bouncer.wasm"))
	require.NoError(t, err, "run `cargo component build --release` in pkg/invoke/wasm/fixtures/bouncer")
	return code
}

// Two proxies onto one service, both guarded by one authorizer, which decides from
// what it is asked: the service each proxy says it speaks.
func TestAProxysAuthorizerDecidesWhichConnectionIsCarried(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Services: []string{service.Manifests, service.Worker, service.Keyring, service.CM, service.Placement, service.Proxy, service.DNS,
			storageService.Descriptor.Name, service.Registry, service.PLM, service.Builder, service.Auth},
		Container: containers.Docker,
		// A PROXY'S SRV NAME IS IN THE CLOUD'S ZONE, so the cloud names one: cm gives
		// SRV ids only where it keeps the zone's names.
		Configure: func(_ int, c *instance.Config) { c.CloudFqdn = "tau.dream.test" },
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	pids := u.Pids()
	require.NotEmpty(t, pids)
	at := publish(t, u, pids[:1], deployed{name: "with/proxy/authorizer"}, artifacts{"bouncer": bouncerWASM(t)})[0]

	srv := cmclient.New(u.Peers()[0]).Srv()
	t.Cleanup(func() { srv.Close() })
	ask := asking(t, at.node)
	dial := func(proxy string) (net.Conn, error) {
		name, err := srv.Get(t.Context(), &cmv1.ResourceRef{
			Deployment: &cmv1.DeploymentRef{Project: at.project, Environment: "prod"},
			Resource:   at.idOf(t, "proxy", proxy),
		})
		if err != nil {
			return nil, err
		}
		return tunnelTo(ask, name.GetFqdn())
	}

	// CARRIED, which also proves the authorizer runs: one that could not be run
	// refuses every connection.
	proof := fmt.Sprintf("/tau-proof-%d", time.Now().UnixNano())
	var last string
	require.Eventually(t, func() bool {
		conn, err := dial("open")
		if err != nil {
			last = err.Error()
			return false
		}
		defer conn.Close()
		last, err = exchange(conn, proof)
		if err != nil {
			last = err.Error()
			return false
		}
		return strings.Contains(last, "GET "+proof+" ")
	}, 3*time.Minute, time.Second, "the open proxy never carried a connection to the service: %s", &lastSaid{&last})

	// REFUSED: the same service behind it, just reached, so a connection closed before
	// a byte comes back is the authorizer's answer.
	require.Eventually(t, func() bool {
		conn, err := dial("mute")
		if err != nil {
			last = err.Error()
			return false
		}
		defer conn.Close()
		said, err := exchange(conn, proof)
		last = fmt.Sprintf("%q, %v", said, err)
		return said == "" && hungUp(err)
	}, time.Minute, time.Second, "the mute proxy was not refused: %s", &lastSaid{&last})
}

// hungUp is an error that says the far end closed the connection, not that it is
// still silent.
func hungUp(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// tunnelTo dials what the SRV name says: the port its record names, at an address
// the name answers.
func tunnelTo(ask func(string, uint16) *dns.Msg, fqdn string) (net.Conn, error) {
	reply := ask(fqdn, dns.TypeSRV)
	if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) == 0 {
		return nil, fmt.Errorf("SRV %s: %s", fqdn, dns.RcodeToString[reply.Rcode])
	}
	record, ok := reply.Answer[0].(*dns.SRV)
	if !ok {
		return nil, fmt.Errorf("SRV %s answered a %T", fqdn, reply.Answer[0])
	}
	reply = ask(record.Target, dns.TypeA)
	if reply.Rcode != dns.RcodeSuccess || len(reply.Answer) == 0 {
		return nil, fmt.Errorf("A %s: %s", record.Target, dns.RcodeToString[reply.Rcode])
	}
	a, ok := reply.Answer[0].(*dns.A)
	if !ok {
		return nil, fmt.Errorf("A %s answered a %T", record.Target, reply.Answer[0])
	}
	return net.DialTimeout("tcp", net.JoinHostPort(a.A.String(), strconv.Itoa(int(record.Port))), 10*time.Second)
}

// exchange speaks HTTP over conn and answers the response's body.
func exchange(conn net.Conn, path string) (string, error) {
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodGet, "http://proxied"+path, nil)
	if err != nil {
		return "", err
	}
	req.Close = true
	if err := req.Write(conn); err != nil {
		return "", err
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return string(body), err
}
