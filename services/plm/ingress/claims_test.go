package ingress

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/cm/cmtest"
	"github.com/taubyte/tau/services/keyring/keyringtest"
)

func TestTheClaimRouteSeamSaysWhatIsMalformed(t *testing.T) {
	// A cm node, finding the keyring it seals under by discovery, and a caller on it.
	mn := peertest.Net(t)
	kr := servicetest.New(t, mn)
	keyringtest.Serve(t, kr)
	in := servicetest.New(t, mn, kr)
	cmtest.Serve(t, in, cmclient.HostConfig{CloudFqdn: "tau.example", CM: cmclient.Config{Certificate: cmclient.CertificateConfig{Zone: "tau.example"}}})

	servicetest.Finds(t, in, cmclient.Protocol, in.ID())
	d := cmclient.New(in).Domains()
	t.Cleanup(func() { d.Close() })

	// The first claim mints the cloud's domain key, once the keyring has a ring.
	var c DomainClaim
	var err error
	require.Eventually(t, func() bool {
		c, err = claims{d}.Claim(t.Context(), claimingProject, "shop.test")
		return err == nil
	}, 30*time.Second, 20*time.Millisecond, "no claim was ever signed")
	require.Regexp(t, `^[0-9a-f]{8}\.shop\.test$`, c.Entry, "under a label of the project's own")
	require.Equal(t, "txt", c.Type)
	require.NotEmpty(t, c.Token)

	_, err = claims{d}.Claim(t.Context(), "not a project id", "shop.test")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	none := cmclient.New(servicetest.New(t, mn)).Domains()
	_, err = claims{none}.Claim(t.Context(), claimingProject, "shop.test")
	require.ErrorIs(t, err, cmclient.ErrNoPeers)
}

// claimingProject is a project as auth issues its id.
const claimingProject = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"
