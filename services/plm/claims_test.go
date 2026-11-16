package plm

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	"github.com/taubyte/tau/services/cm"
	"github.com/taubyte/tau/services/keyring"
	"github.com/taubyte/tau/services/plm/ingress"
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
	db, err := kvdbmock.New().New(nil, cm.Name, 0)
	require.NoError(t, err)
	svc, err := cm.Open(servicetest.As(in, cm.Name), db, cm.Config{Certificate: cm.CertificateConfig{Zone: "tau.example"}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { svc.Close() })
	require.NoError(t, svc.Start(t.Context()))

	d, err := cm.NewDomains(h, members{in.ID()})
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })

	// The first claim mints the cloud's domain key, once the keyring has a ring.
	var c ingress.DomainClaim
	require.Eventually(t, func() bool {
		c, err = claims{d}.Claim(t.Context(), "QmNTj7BY3YNySGaUrfuWjkomCME8fTcynvgHiNdX1hyLME", "shop.test")
		return err == nil
	}, 30*time.Second, 20*time.Millisecond, "no claim was ever signed")
	require.Equal(t, "QmNTj7BY.shop.test", c.Entry)
	require.Equal(t, "txt", c.Type)
	require.NotEmpty(t, c.Token)

	_, err = claims{d}.Claim(t.Context(), "not a cid", "shop.test")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	none, err := cm.NewDomains(h, members{})
	require.NoError(t, err)
	_, err = claims{none}.Claim(t.Context(), "QmNTj7BY3YNySGaUrfuWjkomCME8fTcynvgHiNdX1hyLME", "shop.test")
	require.ErrorIs(t, err, cm.ErrNoMembers)
}

// members is the cm nodes a test names.
type members []libp2ppeer.ID

func (m members) Members() []libp2ppeer.ID { return m }
