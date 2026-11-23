package invoke

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

// The two calls a proxy makes of the pool, both pooled, and both refusing a tier
// that does not serve their world rather than defaulting.

// steering is an instance that serves both proxy worlds, recording what it was
// handed so a test can prove the arguments crossed.
type steering struct {
	sawConn   *Connection
	sawPeeked []byte
	sawAsked  *Connection

	direct    func() (*Direction, error)
	authorize func() (*Verdict, error)
}

// A proxy world's instance still has to be an Instance: the pool starts and
// closes it like any other, and only the side interface differs.
func (s *steering) Serve(context.Context, *Request) (*Response, error) {
	return &Response{Status: 200}, nil
}

func (s *steering) Close() error { return nil }

func (s *steering) Direct(_ context.Context, conn *Connection, peeked []byte) (*Direction, error) {
	s.sawConn, s.sawPeeked = conn, peeked
	return s.direct()
}

func (s *steering) Authorize(_ context.Context, conn *Connection) (*Verdict, error) {
	s.sawAsked = conn
	return s.authorize()
}

// steers is a runtime whose one instance is the given steering.
type steers struct{ inst Instance }

func (s steers) Name() string { return "fake" }

func (s steers) Start(context.Context, Spec) (Instance, error) { return s.inst, nil }

func (s steers) Close() error { return nil }

func conn() *Connection {
	return &Connection{Source: "203.0.113.7:51000", Host: "db.example.com", Protocol: "postgres", Transport: "tcp"}
}

func TestThePoolAsksAProxyRouterWhereAConnectionGoes(t *testing.T) {
	inst := &steering{direct: func() (*Direction, error) {
		return &Direction{To: &Endpoint{Kind: "service", Name: "db", Port: "pg"}}, nil
	}}
	p, _ := newPool(t, steers{inst: inst}, nil)

	out, err := p.Direct(t.Context(), spec("shop/prod/function/usher", "r1"), conn(), []byte("pgwire"))
	require.NoError(t, err)
	require.Equal(t, "db", out.To.Name)
	require.Equal(t, "pg", out.To.Port)

	require.Equal(t, "db.example.com", inst.sawConn.Host)
	require.Equal(t, "pgwire", string(inst.sawPeeked))
}

func TestThePoolAsksAProxyAuthorizerWhetherAConnectionIsCarried(t *testing.T) {
	inst := &steering{authorize: func() (*Verdict, error) {
		return &Verdict{Refused: "not from there"}, nil
	}}
	p, _ := newPool(t, steers{inst: inst}, nil)

	out, err := p.Authorize(t.Context(), spec("shop/prod/function/bouncer", "r1"), conn())
	require.NoError(t, err)
	require.Equal(t, "not from there", out.Refused)
	require.Equal(t, "203.0.113.7:51000", inst.sawAsked.Source)
}

func TestATierThatRunsNeitherProxyWorldRefuses(t *testing.T) {
	p, _ := newPool(t, newFakeRuntime("fake"), nil)

	_, err := p.Direct(t.Context(), spec("shop/prod/function/usher", "r1"), conn(), nil)
	require.ErrorIs(t, err, ErrNoRuntime)
	require.ErrorContains(t, err, "no proxy router")

	_, err = p.Authorize(t.Context(), spec("shop/prod/function/bouncer", "r1"), conn())
	require.ErrorIs(t, err, ErrNoRuntime)
	require.ErrorContains(t, err, "no proxy authorizer")
}

func TestThePoolPassesAProxyWorldsFailureBack(t *testing.T) {
	boom := errors.New("the component trapped")

	inst := &steering{
		direct:    func() (*Direction, error) { return nil, boom },
		authorize: func() (*Verdict, error) { return nil, boom },
	}
	p, _ := newPool(t, steers{inst: inst}, nil)

	_, err := p.Direct(t.Context(), spec("shop/prod/function/usher", "r1"), conn(), nil)
	require.ErrorIs(t, err, boom)

	_, err = p.Authorize(t.Context(), spec("shop/prod/function/bouncer", "r1"), conn())
	require.ErrorIs(t, err, boom)
}

func TestEnoughIsWhatStopsAPeekLoopSpinning(t *testing.T) {
	require.True(t, (&Direction{More: 4}).Enough(4), "it has been shown what it asked for")
	require.True(t, (&Direction{More: 4}).Enough(9), "and more than it asked for")
	require.False(t, (&Direction{More: 4}).Enough(3))
	require.True(t, (&Direction{}).Enough(0), "a decision that wants nothing wants nothing more")
}

// zoning is a runtime answering a zone's resolver itself, recording the question.
type zoning struct {
	steers
	asked Question
}

func (z *zoning) Resolve(_ context.Context, spec Spec, q Question) (*Resolution, error) {
	z.asked = q
	return &Resolution{Exists: true, Records: []string{spec.Name}}, nil
}

func TestThePoolAsksAResolverThroughItsTier(t *testing.T) {
	z := &zoning{}
	p, _ := newPool(t, z, nil)

	out, err := p.Resolve(t.Context(), spec("shop/prod/function/geo", "r1"), Question{Name: "geo.example.com.", Type: "A"})
	require.NoError(t, err)
	require.Equal(t, &Resolution{Exists: true, Records: []string{"shop/prod/function/geo"}}, out)
	require.Equal(t, Question{Name: "geo.example.com.", Type: "A"}, z.asked)

	_, err = p.Resolve(t.Context(), Spec{Runtime: "fake"}, Question{})
	require.Error(t, err, "a spec naming nothing is refused before the tier is asked")

	_, err = p.Resolve(t.Context(), Spec{Runtime: "container", Name: "geo", Revision: "1"}, Question{})
	require.ErrorIs(t, err, ErrNoRuntime)

	require.NoError(t, p.Close())
	_, err = p.Resolve(t.Context(), spec("shop/prod/function/geo", "r1"), Question{})
	require.ErrorIs(t, err, ErrPoolClosed)
}

func TestATierThatRunsNoResolverRefuses(t *testing.T) {
	p, _ := newPool(t, newFakeRuntime("fake"), nil)
	_, err := p.Resolve(t.Context(), spec("shop/prod/function/geo", "r1"), Question{Name: "geo.example.com.", Type: "A"})
	require.ErrorIs(t, err, ErrNoRuntime)
	require.ErrorContains(t, err, "no dns resolver")
}
