package githost

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

type signing struct {
	bare
	scopes []string
}

func (d *signing) OAuth() OAuth {
	return OAuth{AuthorizeURL: "https://" + d.host + "/a", TokenURL: "https://" + d.host + "/t", Scopes: d.scopes}
}

func TestOAuthIsAFaceNeverAZeroValue(t *testing.T) {
	plain := &bare{host: "plain.example"}
	signs := &signing{bare: bare{host: "signs.example"}, scopes: []string{"repo"}}
	reg, err := New(Policy{}, Binding{Host: plain.host, Driver: plain}, Binding{Host: signs.host, Driver: signs})
	require.NoError(t, err)

	_, err = reg.OAuth(plain.host)
	var unsupported *UnsupportedError
	require.True(t, errors.As(err, &unsupported))
	require.Equal(t, CapSignIn, unsupported.Capability)

	_, err = reg.OAuth("nobody.example")
	var none *NoDriverError
	require.True(t, errors.As(err, &none))

	o, err := reg.OAuth(signs.host)
	require.NoError(t, err)
	require.Equal(t, "https://signs.example/t", o.TokenURL)
	// The scopes are a copy: a caller appending to them does not change the
	// driver's.
	o.Scopes[0] = "changed"
	o2, err := reg.OAuth(signs.host)
	require.NoError(t, err)
	require.Equal(t, []string{"repo"}, o2.Scopes)

	s, err := reg.Host(signs.host, Token("t"))
	require.NoError(t, err)
	require.True(t, s.Capabilities().Has(CapSignIn))
}

// trusting is a transport that is not the machine's default.
type trusting struct{ http.RoundTripper }

// A forge's sign-in is reached over the transport it was bound with, the one that
// trusts its CA; one bound with none is reached over the machine's default.
func TestSignInIsReachedOverTheForgesTransport(t *testing.T) {
	own := &signing{bare: bare{host: "own.example"}}
	plain := &signing{bare: bare{host: "plain.example"}}
	rt := trusting{http.DefaultTransport}
	reg, err := New(Policy{}, Binding{Host: own.host, Driver: own, Transport: rt}, Binding{Host: plain.host, Driver: plain})
	require.NoError(t, err)

	o, err := reg.OAuth(own.host)
	require.NoError(t, err)
	require.Equal(t, rt, o.Client.Transport)
	o, err = reg.OAuth(plain.host)
	require.NoError(t, err)
	require.Nil(t, o.Client.Transport)
}
