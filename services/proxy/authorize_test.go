package proxy

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

// The authorizer is asked once, before anything is dialled: a refusal must reach no
// workload, so each test checks where the proxy went as well as what came back.

// bouncing is an authorizer fake recording what it was asked.
type bouncing struct {
	mu    sync.Mutex
	at    []specs.Address
	conns []*invoke.Connection

	answer func(*invoke.Connection) (*invoke.Verdict, error)
}

func (b *bouncing) authorize(at specs.Address, conn *invoke.Connection) (*invoke.Verdict, error) {
	b.mu.Lock()
	b.at = append(b.at, at)
	b.conns = append(b.conns, conn)
	b.mu.Unlock()
	return b.answer(conn)
}

func (b *bouncing) asked() ([]specs.Address, []*invoke.Connection) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]specs.Address(nil), b.at...), append([]*invoke.Connection(nil), b.conns...)
}

// guarded is a proxy whose connections the authorizer named `bouncer` is asked about;
// shape changes the resource first.
func guarded(t *testing.T, b *bouncing, shape func(map[string]any)) (Socket, *workers, *warnings) {
	t.Helper()

	res := servable()
	res["authorizer"] = map[string]any{"name": "bouncer", "namespace": "/edge"}
	if shape != nil {
		shape(res)
	}

	w := &workers{said: "pong:", authorize: b.authorize}
	s, said := served(t, Config{CloudFqdn: "tau.example.io"}, res, w)

	sock, err := s.Serve(t.Context(), pgwire())
	require.NoError(t, err)
	return sock, w, said
}

func TestAnAllowedConnectionIsCarried(t *testing.T) {
	b := &bouncing{answer: func(*invoke.Connection) (*invoke.Verdict, error) { return &invoke.Verdict{}, nil }}
	sock, w, _ := guarded(t, b, nil)

	require.Equal(t, "pong:ping", says(t, sock, "ping"))

	at, conns := b.asked()
	require.Len(t, at, 1, "asked once for the connection, not per chunk")
	require.Equal(t, "bouncer", at[0].Name)
	require.Equal(t, specs.KindFunction, at[0].Kind)
	require.Equal(t, []string{"edge"}, at[0].Scope, "in the namespace the proxy named")
	require.Equal(t, "postgres", conns[0].Protocol, "and told what it is deciding about")
	require.NotEmpty(t, conns[0].Source)

	to, _ := w.asked()
	require.Equal(t, "db", to.Name)
}

func TestTheAuthorizerIsToldTheServiceItsSocketIsPublishedUnder(t *testing.T) {
	b := &bouncing{answer: func(*invoke.Connection) (*invoke.Verdict, error) { return &invoke.Verdict{}, nil }}
	sock, _, _ := guarded(t, b, func(res map[string]any) { speaking(res, "db", "postgresql") })

	require.Equal(t, "pong:ping", says(t, sock, "ping"))
	_, conns := b.asked()
	require.Len(t, conns, 1)
	require.Equal(t, "postgresql", conns[0].Protocol, "the zone's label, not the proxy's own")
	require.Equal(t, "db.shop.example.com", conns[0].Host)
}

func TestARefusedConnectionReachesNothing(t *testing.T) {
	b := &bouncing{answer: func(*invoke.Connection) (*invoke.Verdict, error) {
		return &invoke.Verdict{Refused: "not from there"}, nil
	}}
	sock, w, said := guarded(t, b, nil)

	require.Empty(t, says(t, sock, "ping"))
	require.Eventually(t, func() bool { return said.len() > 0 }, 2*time.Second, 10*time.Millisecond)
	require.Contains(t, said.first(), "refused the connection")
	require.Contains(t, said.first(), "not from there", "the reason goes to the operator")

	to, _ := w.asked()
	require.Empty(t, to.Name, "nothing was dialled")
}

func TestAnAuthorizerThatCannotRunRefuses(t *testing.T) {
	b := &bouncing{answer: func(*invoke.Connection) (*invoke.Verdict, error) { return nil, errNotHere }}
	sock, w, said := guarded(t, b, nil)

	require.Empty(t, says(t, sock, "ping"))
	require.Eventually(t, func() bool { return said.len() > 0 }, 2*time.Second, 10*time.Millisecond)
	require.Contains(t, said.first(), "could not be run")

	to, _ := w.asked()
	require.Empty(t, to.Name, "a guard that cannot run does not fail open")
}

func TestTheAuthorizerGuardsARoutedProxyBeforeTheRouterIsAsked(t *testing.T) {
	b := &bouncing{answer: func(*invoke.Connection) (*invoke.Verdict, error) {
		return &invoke.Verdict{Refused: "no"}, nil
	}}
	st := &steering{answer: func([]byte) *invoke.Direction {
		return &invoke.Direction{To: &invoke.Endpoint{Kind: "service", Name: "db", Port: "pg"}}
	}}
	sock, w, _ := guarded(t, b, func(res map[string]any) {
		routed(res)
	})
	w.mu.Lock()
	w.direct = st.direct
	w.mu.Unlock()

	require.Empty(t, says(t, sock, "ping"))
	require.Empty(t, st.peeks(), "the router was never shown a byte")
}

func TestAProxyNamingNoAuthorizerAsksNone(t *testing.T) {
	b := &bouncing{answer: func(*invoke.Connection) (*invoke.Verdict, error) { return &invoke.Verdict{Refused: "no"}, nil }}
	sock, _, _ := guarded(t, b, func(res map[string]any) { delete(res, "authorizer") })

	require.Equal(t, "pong:ping", says(t, sock, "ping"))
	at, _ := b.asked()
	require.Empty(t, at)
}
