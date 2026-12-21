package placementtest_test

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/specs"
	tcc "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/cm/settings"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placementService "github.com/taubyte/tau/services/placement"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
)

const (
	proxy = "proxy"
	name  = "db.example.com"
)

// socket is the one socket the reporting node holds for name.
func socket(port int) placements.Report {
	return placements.Report{Room: 0.8, Addresses: []string{"203.0.113.7"}, Placements: []placements.Placement{
		{Resource: name, Port: port, Protocol: "postgres", Transport: "tcp"},
	}}
}

// read is what a reader is told about name, advised and carried, once it says want.
func read(t *testing.T, c *placements.Client, want int) [2][]placements.Candidate {
	t.Helper()
	var out [2][]placements.Candidate
	require.Eventually(t, func() bool {
		advised, err := c.Advise(t.Context(), proxy, name)
		if err != nil || len(advised) == 0 || advised[0].Port != want {
			return false
		}
		carried, err := c.Carried(t.Context(), proxy, name)
		out = [2][]placements.Candidate{advised, carried}
		return err == nil
	}, 30*time.Second, 20*time.Millisecond, "the reader was never told port %d", want)
	return out
}

// The mock tells a reader what placement does: the advice it was given, field for
// field, and a change to it, as placement tells a reader a report that changed.
func TestTheMockAnswersAsPlacementDoes(t *testing.T) {
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, cmmock.New(settings.Defaults()).On(node.For(t, service.CM)))
	p, err := placementService.New(node.For(t, placements.Descriptor.Name))
	require.NoError(t, err)
	node.Start(t, placements.Descriptor.Name, p)

	reporter := servicetest.New(t, mn, node)
	reports := placements.NewClient(servicetest.As(reporter, proxy))
	t.Cleanup(func() { reports.Close() })
	reader := servicetest.New(t, mn, node)
	real := placements.NewClient(servicetest.As(reader, "reader"))
	t.Cleanup(func() { real.Close() })

	require.Eventually(t, func() bool { return reports.Update(t.Context(), proxy, socket(40001)) == nil }, 30*time.Second, 20*time.Millisecond)
	first := read(t, real, 40001)
	require.NoError(t, reports.Update(t.Context(), proxy, socket(40002)))
	second := read(t, real, 40002)

	apart := peertest.Net(t)
	m := servicetest.New(t, apart)
	mock := placementtest.Serve(t, m)
	reader = servicetest.New(t, apart, m)
	mocked := placements.NewClient(servicetest.As(reader, "reader"))
	t.Cleanup(func() { mocked.Close() })

	mock.Set(proxy, name, placements.Advice{Candidates: first[0], Carriers: len(first[1])})
	require.Equal(t, first, read(t, mocked, 40001))
	mock.Set(proxy, name, placements.Advice{Candidates: second[0], Carriers: len(second[1])})
	require.Equal(t, second, read(t, mocked, 40002), "a change reaches a reader that holds the first answer")
	require.Equal(t, name, mock.Asked()[0])
}

// What a test sets beyond one resource's advice: advice for every resource of a
// service, a placement that cannot answer, and what services report and ask.
func TestTheMockAnswersEveryResourceFailsAndRecords(t *testing.T) {
	mn := peertest.Net(t)
	m := servicetest.New(t, mn)
	mock := placementtest.Serve(t, m)
	in := servicetest.New(t, mn, m)
	c := placements.NewClient(servicetest.As(in, "gateway"))
	t.Cleanup(func() { c.Close() })

	every := placements.Advice{Candidates: []placements.Candidate{{Peer: m.ID(), Room: 1, Addresses: []string{"203.0.113.1"}}}, Carriers: 1}
	mock.SetEvery("gateway", every)
	require.Eventually(t, func() bool {
		got, err := c.Advise(t.Context(), "gateway", "shop.example.com")
		return err == nil && len(got) == 1 && got[0].Peer == m.ID()
	}, 10*time.Second, 10*time.Millisecond)
	got, err := c.Advise(t.Context(), "gateway", "other.example.com")
	require.NoError(t, err)
	require.Equal(t, every.Candidates, got, "every resource of the service")

	require.Eventually(t, func() bool { return c.Update(t.Context(), "gateway", placements.Report{Room: 0.5}) == nil }, 10*time.Second, 10*time.Millisecond)
	require.Len(t, mock.Updates("gateway"), 1)
	require.Equal(t, 0.5, mock.Updates("gateway")[0].GetRoom())

	allowed, _, err := c.Provision(t.Context(), "gateway", "shop.example.com")
	require.NoError(t, err)
	require.True(t, allowed)

	mock.Fail(errors.New("placement is out"))
	require.Eventually(t, func() bool {
		_, err := c.Advise(t.Context(), "gateway", "third.example.com")
		return err != nil
	}, 10*time.Second, 10*time.Millisecond, "a placement that cannot answer is an error")
	mock.Fail(nil)
	_, err = c.Advise(t.Context(), "gateway", "fourth.example.com")
	require.NoError(t, err)
}

// listening is what a proxy reading c is told it carries, once it says want.
func listening(t *testing.T, c *placements.Client, want int) []placements.Listener {
	t.Helper()
	var out []placements.Listener
	require.Eventually(t, func() bool {
		var err error
		out, err = c.Listeners(t.Context())
		return err == nil && len(out) == want
	}, 30*time.Second, 20*time.Millisecond, "the proxy was never told it carries %d", want)
	return out
}

// The mock tells a proxy what placement does: the proxy resources it carries, field
// for field, and a change to them.
func TestTheMockTellsAProxyWhatPlacementDoes(t *testing.T) {
	const project = "5b2f0c1e-8a4d-4f6b-9c3e-2d7a1b8e4f60"
	cc, err := tcc.New(tcc.WithLocal(filepath.Join("..", "..", "..", "instance", "dream", "projects", "with", "proxy")), tcc.WithBranch("main"), tcc.WithProject(project))
	require.NoError(t, err)
	obj, _, err := cc.Compile(t.Context())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	compiled, err := specs.Encode(mapped)
	require.NoError(t, err)

	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, cmmock.New(settings.Defaults()).On(node.For(t, service.CM)))
	reg, err := manifestsService.New(node.For(t, manifests.Descriptor.Name))
	require.NoError(t, err)
	node.Start(t, manifests.Descriptor.Name, reg)
	_, err = reg.Local().Publish(t.Context(), manifests.Publication{Project: project, Environment: "prod", Revision: 1, Compiled: compiled,
		Views: []manifests.View{{Destination: tcc.DefaultRegion, Compiled: compiled}}})
	require.NoError(t, err)
	p, err := placementService.New(node.For(t, placements.Descriptor.Name))
	require.NoError(t, err)
	node.Start(t, placements.Descriptor.Name, p)

	at := servicetest.New(t, mn, node)
	real := placements.NewClient(servicetest.As(at, proxy))
	t.Cleanup(func() { real.Close() })
	require.Eventually(t, func() bool { return real.Update(t.Context(), proxy, placements.Report{Room: 1}) == nil }, 30*time.Second, 20*time.Millisecond)
	carried := listening(t, real, 1)

	apart := peertest.Net(t)
	m := servicetest.New(t, apart)
	mock := placementtest.Serve(t, m)
	in := servicetest.New(t, apart, m)
	mocked := placements.NewClient(servicetest.As(in, proxy))
	t.Cleanup(func() { mocked.Close() })

	require.Empty(t, listening(t, mocked, 0), "a proxy nothing was set for carries nothing")
	mock.SetListeners(in.ID(), carried...)
	require.Equal(t, carried, listening(t, mocked, 1), "a change reaches a proxy that holds the first answer")

	mock.Fail(errors.New("placement is out"))
	require.Eventually(t, func() bool {
		_, err := mocked.Listeners(t.Context())
		return err != nil
	}, 10*time.Second, 10*time.Millisecond, "a placement that cannot answer is an error")
}
