package instance

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/taubyte/tau/pkg/clients/git/drivers"
	"github.com/taubyte/tau/pkg/containers"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	echov1 "github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1"
	"github.com/taubyte/tau/p2p/rpc/testdata/gen/echo/v1/echov1connect"
	"github.com/taubyte/tau/services/cm"
	cmclient "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifestsService "github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/storage"
	storageclient "github.com/taubyte/tau/services/storage/client"
)

const addedName = "added"

var echoProtocol = rpc.Protocol(echov1connect.EchoServiceName)

type echoes struct {
	echov1connect.UnimplementedEchoServiceHandler
}

func (echoes) Unary(_ context.Context, req *connect.Request[echov1.EchoRequest]) (*connect.Response[echov1.EchoResponse], error) {
	return connect.NewResponse(&echov1.EchoResponse{Payload: req.Msg.GetPayload()}), nil
}

type closed struct{ done chan struct{} }

func (c *closed) Close() error { close(c.done); return nil }

// recording is a service that keeps the Host it was started with.
type recording struct {
	host   Host
	closer *closed
}

func (r *recording) service() as {
	return as{name: addedName, Service: started{
		start: func(_ context.Context, h Host) error {
			r.host = h
			r.closer = &closed{done: make(chan struct{})}
			return nil
		},
		close: func() error { return r.closer.Close() },
	}}
}

// A node refuses services it cannot run, and a list naming what it was not handed.
func TestWhatANodeIsHandedIsChecked(t *testing.T) {
	added := as{name: addedName, Service: started{}}
	for name, tc := range map[string]struct {
		services service.Shipped
		runs     []string
	}{
		"no name":    {services: shipped(as{Service: started{}})},
		"nil":        {services: shipped(nil)},
		"twice":      {services: shipped(added, added)},
		"shipped":    {services: shipped(as{name: service.Manifests, Service: started{}})},
		"misspelled": {services: shipped(added), runs: []string{"addd"}},
	} {
		t.Run(name, func(t *testing.T) {
			mn := peertest.Net(t)
			runs := tc.runs
			if runs == nil {
				runs = []string{addedName}
			}
			_, err := New(mockPeer(t, mn), rooted(t, Config{Services: runs}), tc.services)
			require.Error(t, err)
		})
	}
}

// asking is a catalog that keeps the names it was asked to make, and makes none of
// those in refuse.
type asking struct {
	*has
	refuse []string
	asked  []string
}

func (a *asking) New(name string, h service.Host) (service.Service, error) {
	a.asked = append(a.asked, name)
	if slices.Contains(a.refuse, name) {
		return nil, nil
	}
	return a.has.New(name, h)
}

// refuses is a service whose New refuses the host it is given.
type refuses struct{}

var errRefused = errors.New("refused")

func (refuses) Descriptor() service.Descriptor    { return service.Descriptor{Name: addedName} }
func (refuses) New(Host) (service.Service, error) { return nil, errRefused }

// A NODE MAKES ONLY THE SERVICES ITS CONFIG NAMES, as it starts them, in the order
// shipped, whatever it is shipped.
func TestANodeMakesOnlyTheServicesItRuns(t *testing.T) {
	mn := peertest.Net(t)
	catalog := &asking{has: shipped()}
	n, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{service.Manifests, service.CM}}), catalog, withKVDB(&memFactory{}), mockRaft())
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	require.Empty(t, catalog.asked, "nothing is made before the node starts")
	require.NoError(t, n.Start(t.Context()))
	require.Equal(t, []string{service.CM, service.Manifests}, catalog.asked)

	refusing, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{service.Manifests}}), &asking{has: shipped(), refuse: []string{service.Manifests}}, withKVDB(&memFactory{}), mockRaft())
	require.NoError(t, err)
	t.Cleanup(func() { refusing.Close() })
	require.ErrorContains(t, refusing.Start(t.Context()), "described but not made")

	failing, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{addedName}}), shipped(refuses{}), withKVDB(&memFactory{}), mockRaft())
	require.NoError(t, err)
	t.Cleanup(func() { failing.Close() })
	require.ErrorIs(t, failing.Start(t.Context()), errRefused, "a service its New refuses fails the node")

	_, err = New(mockPeer(t, mn), rooted(t, Config{}), nil)
	require.ErrorContains(t, err, "nothing shipped")
}

func TestAServiceTheComposerServesFirstIsWhatTheNodeServes(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	mocked := cmclient.Defaults()
	mocked.Replication = 7
	n, _, _ := makeNode(t, mn, Config{Services: []string{cm.Name}})
	n.Serve(cmclient.Protocol, cmmock.New(mocked).On(n.HostOf(cm.Name)))
	require.NoError(t, n.Start(ctx))

	got, ok := service.Local[cmclient.Source](n.HostOf(cm.Name), cmclient.Protocol)
	require.True(t, ok, "nothing on the node answers the region's settings")
	region, err := got.Settings(ctx)
	require.NoError(t, err)
	require.Equal(t, 7, region.Replication, "the shipped cm replaced its mocked version")

	shipped, _, _ := makeNode(t, mn, Config{Services: []string{cm.Name}})
	require.NoError(t, shipped.Start(ctx))
	got, ok = service.Local[cmclient.Source](shipped.HostOf(cm.Name), cmclient.Protocol)
	require.True(t, ok, "the cm a node runs does not say it serves cm's protocol")
	region, err = got.Settings(ctx)
	require.NoError(t, err)
	require.Equal(t, cmclient.Defaults(), region)
}

func TestAnEmptyServiceListRunsAddedServicesToo(t *testing.T) {
	mn := peertest.Net(t)
	r := &recording{}
	n, _, _ := makeNodeOf(t, mn, Config{}, shipped(r.service()))
	require.Contains(t, n.Services(), addedName)
	require.NoError(t, n.Start(t.Context()))
	require.NotNil(t, r.host)
}

func TestAnAddedServiceTheConfigDoesNotNameDoesNotStart(t *testing.T) {
	mn := peertest.Net(t)
	r := &recording{}
	n, _, _ := makeNodeOf(t, mn, Config{Services: []string{service.Manifests}}, shipped(r.service()))
	require.NoError(t, n.Start(t.Context()))
	require.Nil(t, r.host)
	require.Nil(t, n.Handler(), "nothing it serves runs here")
}

func TestAServiceIsGivenItsInstance(t *testing.T) {
	mn := peertest.Net(t)
	r := &recording{}
	handed := ships(r.service())
	n, h, _ := makeNodeOf(t, mn, Config{Services: []string{addedName}}, handed)
	require.NoError(t, n.Start(t.Context()))
	host := r.host
	require.NotNil(t, host)

	require.Equal(t, h, host.Peer().Host())
	require.NotNil(t, host.Peer().Messaging())
	require.NotEmpty(t, host.Root())

	// WHAT RUNS BESIDE IT, a service reaches by the type it wants.
	reg, ok := service.Get[*manifestsService.State](host)
	require.False(t, ok, "no register runs here")
	require.Nil(t, reg)
	_, ok = service.Get[as](host)
	require.True(t, ok, "and so does the service itself, once started")

	// Its node answers who serves a protocol: itself once a service here listens on it.
	require.Empty(t, discovery.Find(host.Peer(), "/tau/added/v2").Known())
	srv, err := rpc.Listen(t.Context(), host.Peer().Host(), "/tau/added/v2", http.NewServeMux())
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	require.Equal(t, []libp2ppeer.ID{h.ID()}, discovery.Find(host.Peer(), "/tau/added/v2").Known())

	require.NoError(t, n.Close())
	select {
	case <-r.closer.done:
	default:
		t.Fatal("the instance closed without closing the service")
	}
}

func TestAServiceListensOnItsInstancesPeer(t *testing.T) {
	mn := peertest.Net(t)
	var server *rpc.Server
	svc := started{
		start: func(_ context.Context, h Host) error {
			mux := http.NewServeMux()
			mux.Handle(echov1connect.NewEchoServiceHandler(echoes{}))
			var err error
			server, err = rpc.Listen(context.Background(), h.Peer().Host(), echoProtocol, mux)
			return err
		},
		close: func() error { return server.Close() },
	}

	p := mockPeer(t, mn)
	n, err := New(p, rooted(t, Config{Services: []string{addedName}}), shipped(as{name: addedName, Service: svc}))
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	require.NoError(t, n.Start(t.Context()))

	client, err := rpc.NewClient(callerOf(t, mn, p).Host(), p.ID(), echoProtocol)
	require.NoError(t, err)
	defer client.Close()
	echo := echov1connect.NewEchoServiceClient(client.HTTP(), client.URL())
	resp, err := rpctest.Again(t, func() (*connect.Response[echov1.EchoResponse], error) {
		return echo.Unary(t.Context(), connect.NewRequest(&echov1.EchoRequest{Payload: []byte("hi")}))
	})
	require.NoError(t, err)
	require.Equal(t, []byte("hi"), resp.Msg.GetPayload())
	require.Nil(t, n.Handler(), "no gateway, nothing public")
}

func TestAnAddedServiceThatFailsToStartFailsTheNode(t *testing.T) {
	mn := peertest.Net(t)
	refused := errors.New("refused")
	svc := started{start: func(context.Context, Host) error { return refused }}
	n, _, _ := makeNodeOf(t, mn, Config{Services: []string{addedName}}, shipped(as{name: addedName, Service: svc}))
	err := n.Start(t.Context())
	require.ErrorIs(t, err, refused)
	require.Contains(t, err.Error(), addedName)
}

func TestAnAddedServiceDecodesItsOwnConfig(t *testing.T) {
	type settings struct {
		Host  string   `yaml:"host"`
		Hosts []string `yaml:"hosts"`
		Port  int      `yaml:"port"`
	}
	for name, entry := range map[string]any{
		"from a file": map[string]any{"host": "mail.example.com", "hosts": []any{"a", "b"}, "port": 25},
		"from go":     settings{Host: "mail.example.com", Hosts: []string{"a", "b"}, Port: 25},
	} {
		t.Run(name, func(t *testing.T) {
			mn := peertest.Net(t)
			r := &recording{}
			n, _, _ := makeNodeOf(t, mn, Config{Services: []string{addedName}, Sections: map[string]any{addedName: entry}}, shipped(r.service()))
			require.NoError(t, n.Start(t.Context()))
			got := settings{Port: 1}
			require.NoError(t, r.host.Config(&got))
			require.Equal(t, settings{Host: "mail.example.com", Hosts: []string{"a", "b"}, Port: 25}, got)
		})
	}

	t.Run("no entry keeps the defaults", func(t *testing.T) {
		mn := peertest.Net(t)
		r := &recording{}
		n, _, _ := makeNodeOf(t, mn, Config{Services: []string{addedName}}, shipped(r.service()))
		require.NoError(t, n.Start(t.Context()))
		got := settings{Port: 1}
		require.NoError(t, r.host.Config(&got))
		require.Equal(t, settings{Port: 1}, got)
	})

	t.Run("an entry of the wrong shape is an error", func(t *testing.T) {
		mn := peertest.Net(t)
		r := &recording{}
		n, _, _ := makeNodeOf(t, mn, Config{Services: []string{addedName}, Sections: map[string]any{addedName: map[string]any{"port": "many"}}}, shipped(r.service()))
		require.NoError(t, n.Start(t.Context()))
		var got settings
		require.ErrorContains(t, r.host.Config(&got), addedName)
	})

	t.Run("the cloud-wide keys it declares come from the node, once", func(t *testing.T) {
		mn := peertest.Net(t)
		r := &recording{}
		n, _, _ := makeNodeOf(t, mn, Config{
			Services:  []string{addedName},
			CloudFqdn: "tau.example.io",
			Tenancy:   []string{"github.com/acme"},
			Forges:    []drivers.Forge{{Host: "git.example.com", Driver: drivers.Gitea}},
			Container: containers.Declared{Backend: containers.Docker},
			Sections:  map[string]any{addedName: map[string]any{"port": 25}},
		}, shipped(r.service()))
		require.NoError(t, n.Start(t.Context()))
		var got cloudAware
		require.NoError(t, r.host.Config(&got))
		require.Equal(t, cloudAware{
			CloudFqdn: "tau.example.io",
			Tenancy:   []string{"github.com/acme"},
			Forges:    []drivers.Forge{{Host: "git.example.com", Driver: drivers.Gitea}},
			Container: containers.Declared{Backend: containers.Docker},
			Port:      25,
		}, got)

		own := settings{Port: 1}
		require.NoError(t, r.host.Config(&own), "a service that declares none of them is not handed them")
		require.Equal(t, settings{Port: 25}, own)
	})

	t.Run("a cloud-wide key the node leaves empty keeps the default", func(t *testing.T) {
		mn := peertest.Net(t)
		r := &recording{}
		n, _, _ := makeNodeOf(t, mn, Config{Services: []string{addedName}}, shipped(r.service()))
		require.NoError(t, n.Start(t.Context()))
		got := cloudAware{CloudFqdn: "default.example.io"}
		require.NoError(t, r.host.Config(&got))
		require.Equal(t, cloudAware{CloudFqdn: "default.example.io"}, got)
	})
}

// cloudAware is a service's configuration that reads cloud-wide keys beside its own.
type cloudAware struct {
	CloudFqdn string              `yaml:"cloudfqdn"`
	Tenancy   []string            `yaml:"tenancy"`
	Forges    []drivers.Forge     `yaml:"forges"`
	Container containers.Declared `yaml:"container"`
	Port      int                 `yaml:"port"`
}

func TestConfigForAServiceNotAddedIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	_, err := New(mockPeer(t, mn), rooted(t, Config{Sections: map[string]any{"mail": map[string]any{}}}), shipped())
	require.ErrorContains(t, err, `"mail"`)
}

// started is a service a test writes as functions, started with the host it was
// made on.
type started struct {
	start func(context.Context, Host) error
	close func() error
	h     Host
}

func (s started) Start(ctx context.Context) error {
	if s.start == nil {
		return nil
	}
	return s.start(ctx, s.h)
}

func (s started) Close() error {
	if s.close == nil {
		return nil
	}
	return s.close()
}

func TestStorageRunsBesideTheServicesItReaches(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	p := mockPeer(t, mn)
	n, err := New(p, rooted(t, Config{Services: []string{service.Manifests, service.CM, storage.Descriptor.Name}}), shipped())
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	require.NoError(t, n.Start(ctx))
	found(t, n, storage.Protocol)

	// FROM ANOTHER PEER, the way any service reaches it, once it serves: storage listens
	// once it has heard the region's settings from the cm this cloud runs, here on the
	// same node, which is why a write can be acknowledged at all.
	client, err := storageclient.New(callerOf(t, mn, p)).At(p.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	at, err := storageclient.NewAddress("shop", "prod", storageclient.AssetsBucket, "QmPackage")
	require.NoError(t, err)
	v, err := rpctest.Again(t, func() (storageclient.Version, error) {
		return client.Put(ctx, at, "job-1", storageclient.Object{}, strings.NewReader("an artifact"))
	})
	require.NoError(t, err)
	body, err := rpctest.Again(t, func() ([]byte, error) {
		r, err := client.Read(ctx, v.Record.RootCID)
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(r)
		return body, errors.Join(err, r.Close())
	})
	require.NoError(t, err)
	require.Equal(t, "an artifact", string(body))
}

// signIn is auth's configuration as auth reads it: the node's forges, and its own
// section under its name, whose own forge apps are another thing.
type signIn struct {
	Forges []drivers.Forge `yaml:"forges"`
	Auth   struct {
		Forges []string `yaml:"forges"`
	} `yaml:"auth"`
}

// A cloud-wide section reaches every service under its name, and only there: its
// keys never land on the node's own.
func TestACloudWideSectionIsReadUnderItsName(t *testing.T) {
	forges := []drivers.Forge{{Host: "git.example.com", Driver: drivers.Gitea}}
	c, err := Config{Forges: forges, Sections: map[string]any{service.Auth: map[string]any{"forges": []string{"an app"}}}}.withDefaults(handed(shipped().Descriptors()))
	require.NoError(t, err)

	var got signIn
	require.NoError(t, c.Section(service.Auth, &got))
	require.Equal(t, forges, got.Forges, "auth's section put its forge apps over the node's forges")
	require.Equal(t, []string{"an app"}, got.Auth.Forges)

	var other signIn
	require.NoError(t, c.Section(service.Gateway, &other))
	require.Equal(t, []string{"an app"}, other.Auth.Forges, "another service did not read the cloud's section")
}
