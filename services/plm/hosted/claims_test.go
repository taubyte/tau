package hosted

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
	// A cm node, finding the keyring it seals under by discovery.
	mn := peertest.Net(t)
	kr := servicetest.New(t, mn)
	kr.Start(t, keyring.Descriptor.Name, keyring.New())
	in := servicetest.New(t, mn, kr)
	h := in.Host()
	db, err := kvdbmock.New().New(nil, cm.Name, 0)
	require.NoError(t, err)
	svc, err := cm.Open(servicetest.As(in, cm.Name), db, cm.Config{Certificate: cm.CertificateConfig{Zone: "tau.example"}}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { svc.Close() })

	d, err := cm.NewDomains(h, beside{svc})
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

	none, err := cm.NewDomains(h, beside{})
	require.NoError(t, err)
	_, err = claims{none}.Claim(t.Context(), "QmNTj7BY3YNySGaUrfuWjkomCME8fTcynvgHiNdX1hyLME", "shop.test")
	require.ErrorIs(t, err, cm.ErrNoMembers)
}

// beside is a cm store kept beside the caller, and no other cm node.
type beside struct{ store *cm.Store }

func (beside) Members() []libp2ppeer.ID { return nil }
func (b beside) Store() *cm.Store       { return b.store }
