package dns

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	worker "github.com/taubyte/tau/services/worker/client"
)

// resolver_test is about the arm of a zone that is neither a file nor routing:
// a function asked, per question, for names nobody could write down in advance.

// asked is a worker on the network running a zone's resolver: it answers from a
// table, records what it was asked, and runs nothing else.
type asked struct {
	answers map[string]*invoke.Resolution
	err     error

	mu       sync.Mutex
	question []invoke.Question
}

var errNotHere = errors.New("this worker runs only a resolver")

func (a *asked) Lookup(_ context.Context, _ worker.Target, q invoke.Question) (*invoke.Resolution, error) {
	a.mu.Lock()
	a.question = append(a.question, q)
	a.mu.Unlock()
	if a.err != nil {
		return nil, a.err
	}
	// A missing entry is no answer at all, which the wire carries as an error.
	return a.answers[q.Name], nil
}

func (a *asked) questions() []invoke.Question {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.question)
}

// mark is how many questions it has been asked.
func (a *asked) mark() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.question)
}

// rewind lets go of the questions asked since mark, by a query the network failed,
// once none of them was asked twice: one query asks the resolver once.
func (a *asked) rewind(t testing.TB, mark int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	since := a.question[mark:]
	for i, q := range since {
		require.NotContains(t, since[i+1:], q, "one query asked the resolver twice")
	}
	a.question = a.question[:mark]
}

func (*asked) Invoke(context.Context, worker.Target, *invoke.Request) (*invoke.Response, error) {
	return nil, errNotHere
}
func (*asked) Transform(context.Context, worker.Target, *invoke.Request) (*invoke.Outcome, error) {
	return nil, errNotHere
}
func (*asked) Route(context.Context, worker.Target, *invoke.Request) (*invoke.Routing, error) {
	return nil, errNotHere
}
func (*asked) Direct(context.Context, worker.Target, *invoke.Connection, []byte) (*invoke.Direction, error) {
	return nil, errNotHere
}
func (*asked) Authorize(context.Context, worker.Target, *invoke.Connection) (*invoke.Verdict, error) {
	return nil, errNotHere
}
func (*asked) Conn(context.Context, worker.Target, string) (net.Conn, error) { return nil, errNotHere }

func resolving(t *testing.T, apex string, r *asked, lines ...string) server {
	t.Helper()
	return zoned(t, &cloud{}, zoneOf(apex, "warren", lines...), r)
}

func records(lines ...string) *invoke.Resolution {
	return &invoke.Resolution{Exists: true, Records: lines}
}

func TestAResolverAnswersAName(t *testing.T) {
	s := resolving(t, "example.com", &asked{answers: map[string]*invoke.Resolution{
		"geo.example.com.": records("geo 60 IN A 203.0.113.9"),
	}})

	reply := s.ask(t, query("geo.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "203.0.113.9", reply.Answer[0].(*dns.A).A.String())
}

func TestAResolverIsAskedTheAbsoluteNameAndTheType(t *testing.T) {
	r := &asked{answers: map[string]*invoke.Resolution{}}
	s := resolving(t, "example.com", r)

	s.ask(t, query("Geo.Example.COM", dns.TypeAAAA))

	require.Equal(t, []invoke.Question{{Name: "geo.example.com.", Type: "AAAA"}}, r.questions(),
		"absolute and lower-cased, so a guest matching on it need not guess")
}

func TestAWrittenRecordBeatsTheResolver(t *testing.T) {
	r := &asked{answers: map[string]*invoke.Resolution{
		"www.example.com.": records("www 60 IN A 9.9.9.9"),
	}}
	s := resolving(t, "example.com", r, "www 300 IN A 1.2.3.4")

	reply := s.ask(t, query("www.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "1.2.3.4", reply.Answer[0].(*dns.A).A.String(), "the authored line")
	require.Empty(t, r.questions(), "and the expensive arm was never asked")
}

func TestAResolverSayingEmptyIsNoErrorWithNoRecords(t *testing.T) {
	s := resolving(t, "example.com", &asked{answers: map[string]*invoke.Resolution{
		"quiet.example.com.": {Exists: true, Records: []string{}},
	}})

	reply := s.ask(t, query("quiet.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)
}

func TestAResolverSayingAbsentIsNXDomain(t *testing.T) {
	s := resolving(t, "example.com", &asked{answers: map[string]*invoke.Resolution{
		"gone.example.com.": {Exists: false},
	}})

	reply := s.ask(t, query("gone.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeNameError, reply.Rcode)
	require.Empty(t, reply.Answer)
}

// A name the zone points at a resource is the zone's word, so its resolver is not
// asked for its addresses, and saying it is absent does not unmake it.
func TestTheResolverIsNotAskedWhatTheZonePointsAtAResource(t *testing.T) {
	proxies := serving("shop.example.com", node{Peer: "node1", Addresses: []string{"203.0.113.5"}})
	r := &asked{answers: map[string]*invoke.Resolution{"shop.example.com.": {Exists: false}}}
	s := zoned(t, proxies, zoneOf("example.com", "warren").pointing("shop"), r)

	reply := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1, "the proxy serving it")
	require.Empty(t, r.questions())

	mx := s.ask(t, query("shop.example.com", dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, mx.Rcode, "absent from the resolver, the name is still the zone's")
	require.Len(t, r.questions(), 1, "asked only about the type the zone does not answer")
}

func TestAFailingResolverIsNotAnAbsence(t *testing.T) {
	s := resolving(t, "example.com", &asked{err: errors.New("the component would not start")})

	reply := s.ask(t, query("anything.example.com", dns.TypeA))
	require.NotEqual(t, dns.RcodeNameError, reply.Rcode,
		"a resolver that could not run has not said the name is gone")
	require.Equal(t, dns.RcodeServerFailure, reply.Rcode)
}

// Nor about a type at a name the zone holds at another: NOERROR with nothing is
// cached as that type's absence.
func TestAFailingResolverIsNotAnAbsenceAtANameTheZoneHolds(t *testing.T) {
	s := resolving(t, "example.com", &asked{err: errors.New("the component would not start")},
		"www 300 IN A 1.2.3.4")

	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query("www.example.com", dns.TypeMX)).Rcode)
	require.Len(t, s.ask(t, query("www.example.com", dns.TypeA)).Answer, 1, "what the zone says itself is still answered")
}

func TestAResolverGivingNoAnswerLeavesTheZonesWord(t *testing.T) {
	s := resolving(t, "example.com", &asked{answers: map[string]*invoke.Resolution{}},
		"www 300 IN A 1.2.3.4")

	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query("nope.example.com", dns.TypeA)).Rcode,
		"a resolver that gave no answer has said nothing about a name the zone does not hold")

	reply := s.ask(t, query("www.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1, "and the file still answers")
}

func TestAResolvedLineForAnotherNameIsNotAnAnswer(t *testing.T) {
	s := resolving(t, "example.com", &asked{answers: map[string]*invoke.Resolution{
		"geo.example.com.": records("somewhereelse 60 IN A 203.0.113.9"),
	}})

	reply := s.ask(t, query("geo.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)
}

// A zone whose project cannot be read answers nothing its resolver said: there is
// no apex to place the lines under.
func TestAResolvedLineWithNoApexIsNotPlaced(t *testing.T) {
	s := unreadable(t, "example.com", &asked{answers: map[string]*invoke.Resolution{
		"geo.example.com.": records("geo 60 IN A 203.0.113.9"),
	}})

	reply := s.ask(t, query("geo.example.com", dns.TypeA))
	require.Empty(t, reply.Answer, "an apex that could not be read is not an apex")
}

func TestAnUnnamedQtypeIsNotAsked(t *testing.T) {
	r := &asked{answers: map[string]*invoke.Resolution{}}
	s := resolving(t, "example.com", r)

	// 666 has no entry in miekg's TypeToString; 65535 does ("Reserved").
	s.ask(t, query("geo.example.com", 666))
	require.Empty(t, r.questions(), "no text form, so nothing was asked")
}
