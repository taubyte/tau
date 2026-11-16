package service

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
)

// makes makes a recorder on the host it is given, or refuses with err.
type makes struct {
	name string
	err  error
}

func (m makes) Descriptor() Descriptor { return Descriptor{Name: m.name} }

func (m makes) New(h Host) (Service, error) {
	if m.err != nil {
		return nil, m.err
	}
	return &recorder{host: h}, nil
}

func TestMakersMakeTheNamedServiceOnTheHostGiven(t *testing.T) {
	refused := errors.New("no")
	catalog := Makers{makes{name: "a"}, nil, makes{name: "b", err: refused}}
	require.Equal(t, []Descriptor{{Name: "a"}, {}, {Name: "b"}}, catalog.Descriptors())

	h := newFake(t, peertest.Net(t))
	s, err := catalog.New("a", h)
	require.NoError(t, err)
	require.Same(t, Host(h), s.(*recorder).host)

	_, err = catalog.New("b", h)
	require.ErrorIs(t, err, refused)
	_, err = catalog.New("c", h)
	require.ErrorIs(t, err, ErrNotShipped)
}
