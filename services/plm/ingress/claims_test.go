package ingress

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/services/cm"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/keyring"
)

func TestTheClaimRouteSeamSaysWhatIsMalformed(t *testing.T) {
	// A cm node, finding the keyring it seals under by discovery, and a caller on it.
	mn := peertest.Net(t)
	kr := servicetest.New(t, mn)
	k, err := keyring.New(kr.For(t, keyring.Descriptor.Name))
	require.NoError(t, err)
	kr.Start(t, keyring.Descriptor.Name, k)
	in := servicetest.New(t, mn, kr)
	h := in.Host()
	db, err := raftsql.Open(t.Context(), raftsql.Config{Root: t.TempDir(), Name: cm.Name, Protocol: cm.Protocol, Groups: raft.MockGroups{}, Host: h, Peers: service.NewServed(h, nil, rpc.Retry{})})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	svc, err := cm.Open(servicetest.As(in, cm.Name), db, cmclient.Config{Certificate: cmclient.CertificateConfig{Zone: "tau.example"}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { svc.Close() })
	require.NoError(t, svc.Start(t.Context()))

	d, err := cmclient.NewDomains(h, peers{in.ID()})
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })

	// The first claim mints the cloud's domain key, once the keyring has a ring.
	var c DomainClaim
	require.Eventually(t, func() bool {
		c, err = claims{d}.Claim(t.Context(), claimingProject, "shop.test")
		return err == nil
	}, 30*time.Second, 20*time.Millisecond, "no claim was ever signed")
	require.Regexp(t, `^[0-9a-f]{8}\.shop\.test$`, c.Entry, "under a label of the project's own")
	require.Equal(t, "txt", c.Type)
	require.NotEmpty(t, c.Token)

	_, err = claims{d}.Claim(t.Context(), "not a project id", "shop.test")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	none, err := cmclient.NewDomains(h, peers{})
	require.NoError(t, err)
	_, err = claims{none}.Claim(t.Context(), claimingProject, "shop.test")
	require.ErrorIs(t, err, cmclient.ErrNoPeers)
}

// claimingProject is a project as auth issues its id.
const claimingProject = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"

// peers is the cm nodes a test names.
type peers []libp2ppeer.ID

func (m peers) Peers() []libp2ppeer.ID { return m }
