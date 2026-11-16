//go:build dreaming

package dream_test

import (
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
)

// The cloud's public services are named under tau.<cloud> (D108), the cloud being the
// one dream names.
func TestAServiceIsResolvedByNameToTheNodeRunningIt(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Copies: 2,
		Configure: func(index int, c *instance.Config) {
			c.CloudFqdn = "tau.dream.test"
			if index > 0 {
				c.Services = []string{service.PLM}
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	ask := asking(t, nodeOf(t, u, u.Pids()[0]))
	cloud := service.Zone(u.Name())
	name := service.PLM + "." + cloud

	var reply *dns.Msg
	require.Eventually(t, func() bool {
		reply = ask(name, dns.TypeA)
		return reply.Rcode == dns.RcodeSuccess && len(reply.Answer) > 0
	}, 60*time.Second, 500*time.Millisecond, "the frontend's name never resolved")
	a, ok := reply.Answer[0].(*dns.A)
	require.True(t, ok, "answered a %T", reply.Answer[0])
	require.Equal(t, "127.0.0.1", a.A.String(), "a cloud binds loopback only")

	// Only public services are names: a private one, run on this node, is absent.
	for _, private := range []string{service.Manifests, service.DNS, service.CM} {
		require.Equal(t, dns.RcodeNameError, ask(private+"."+cloud, dns.TypeA).Rcode, "%s is private", private)
	}

	// Below a service nothing is published: absent, not unserved.
	require.Equal(t, dns.RcodeNameError, ask("x."+name, dns.TypeA).Rcode)
}
