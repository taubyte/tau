package gateway

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"time"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Every interface here is declared by the consumer and as narrow as the use.

// Hosts answers whose environment a name belongs to. It is one read, and it is
// the first thing that happens to a request.
//
// Both *manifests.State and a manifests client satisfy it, so a node running
// both wires them together with no network.
type Hosts interface {
	ResolveHost(ctx context.Context, fqdn string) (project, environment string, err error)
}

// Admits decides whether a browser may attach to one instance of a bus, and whether a
// request a route guards may pass, with what ops: a worker's admission
// (services/worker/client.Admits), asked of whichever worker answers.
//
// IT IS THE VOCABULARY'S OWN CONTROL and the only one a bus has. A bus with a
// `host:` is reachable from the internet; `instances:` is where the project says
// which of them may exist and who decides. Without this, the only buses a cloud
// could serve were the ones that named nobody.
type Admits interface {
	AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error
	AdmitRequest(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Admission, error)
}

// Workers runs a request against a resource.
//
// THE GATEWAY DOES NOT CHOOSE A NODE. Which worker answers is a routing
// decision made from live measurements (services/discovery), and putting it behind
// this interface is what keeps that decision in one place instead of half here.
// *services/worker.Client satisfies it for a fixed peer; a placement-aware
// implementation satisfies it for a fleet.
type Workers interface {
	Invoke(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Response, error)

	// Transform runs one request through a transformer — a function this
	// gateway declares that traffic passes through on its way in.
	//
	// IT GOES TO A WORKER RATHER THAN RUNNING HERE, which is the whole reason
	// it is on this interface. A transformer is a workload of the same
	// deployment, so the node that is warm for the project is warm for its
	// transformers; a gateway that ran them itself would need a component tier
	// on every edge node and would lose that warmth.
	Transform(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Outcome, error)

	// Route asks a router where one request should go. Same reasons as
	// Transform: a router is a workload of this deployment and decides per
	// request, so it runs where the project is warm.
	Route(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Routing, error)

	// Conn opens a connection to one of a workload's ports, by the name it
	// declared — what a route that names a port is delivered over. See
	// port.go.
	Conn(ctx context.Context, at specs.Address, port string) (net.Conn, error)

	// Files answers one request out of a package's built files, served as the
	// route says. A worker serves them, as it serves every other route; the
	// gateway reads no artifact. See files.go.
	Files(ctx context.Context, at specs.Address, serving site.Serving, method, path string) (*invoke.Response, error)
}

// Buses attaches a caller to an ephemeral bus.
//
// IT IS NOT Workers. Invoking is request-and-answer and ends; an attachment is
// held open for as long as the browser is there, and nothing about it is
// routed — every node that can reach the swarm reaches the same topic, so the
// node that accepted the connection is the node that serves it.
type Buses interface {
	// Attach opens one caller's view of the bus a handle names. The handle is
	// specs.Handle of the resolved resource, which is what a workload's
	// grant carries — the two have to agree or a browser and a workload never
	// meet.
	Attach(ctx context.Context, handle string) (Attachment, error)
}

// Attachment is one connection's view of a bus: what arrives, and what it
// sends. Close releases it and nobody else's.
type Attachment interface {
	// Next blocks until a message arrives, ctx ends, or the attachment closes.
	Next(ctx context.Context) ([]byte, error)

	// Publish sends one message to everything attached, INCLUDING THE SENDER.
	// A bus is n:n and that is what attached means; a client that wants to
	// ignore its own traffic puts something in the payload that says so,
	// because an envelope added here would be a wire format a workload
	// publishing to the same topic does not write.
	Publish(ctx context.Context, message []byte) error

	Close() error
}

// Config is what an operator declared, and ONLY that.
type Config struct {
	// CloudFqdn is the zone this cloud serves, e.g. "tau.example.io".
	//
	// IT IS OPERATOR CONFIG AND NOT PROJECT CONFIG, which is the whole reason a
	// generated host is incomplete in a compiled project: its `<label>` is what the
	// config can know, and the deployment's label and this are the rest. A gateway with
	// none serves only the names whose zones the projects themselves declare. It is
	// the node's cloudfqdn, set by the instance, never a key of its own.
	CloudFqdn string `yaml:"-"`

	// MaxProjects bounds how many compiled projects are held. Default
	// project.DefaultMax.
	MaxProjects int

	// MaxHosts bounds the rate limiter's table of keys. Default 4096. Who owns a
	// name is kept by the manifests reader the gateway resolves it through, until
	// manifests says it moved.
	MaxHosts int

	// Timeout bounds one request end to end. Default 30s.
	Timeout time.Duration

	// MaxBody is the largest request body accepted, in bytes. Default 32MB.
	//
	// A LIMIT IS NOT OPTIONAL HERE. The invocation model buffers a whole body
	// before the workload sees any of it, so an unbounded upload is an
	// unbounded allocation on a public listener.
	MaxBody int64

	// CacheBudget bounds the bytes of answers kept for gateways that say `caching:`.
	// Default DefaultCacheBudget.
	CacheBudget int64

	// TLS says whoever serves this gateway's handler serves it over TLS too, which
	// decides what a name providing its own certificate gets over plain HTTP.
	TLS bool

	// Wildcard is the certificate for this cloud's own zone, which is what a
	// generated name answers a handshake with.
	//
	// IT IS THE OPERATOR'S FOR THE REASON CloudFqdn IS: a generated name ends
	// in a zone no project declares, so no project can hold a key for it. A
	// node with none terminates only the names whose gateways provide a
	// certificate of their own. See tls.go.
	Wildcard certificate.Pair
}

const (
	DefaultMaxHosts = 4096
	DefaultTimeout  = 30 * time.Second
	DefaultMaxBody  = 32 << 20
)

// parts is what a gateway reaches, each built from its host by Start: whose a name is
// and the projects behind it, the workers a request runs on, that admit it and that
// serve a package's files, the node's bus, and cm for certificates.
type parts struct {
	hosts   Hosts
	source  manifests.Source
	workers Workers
	admits  Admits
	buses   Buses
	issuer  Issuer
}

// Issuer issues a certificate for a generated name the operator's wildcard
// does not cover, and answers the CA's HTTP-01 challenges for it while the cloud
// orders from one. services/cm's Certificates is the one a node hands over: it
// orders what nothing keeps yet and answers HTTP-01 from the cloud's account key.
type Issuer interface {
	Certificate(ctx context.Context, name string) (tls.Certificate, error)
	Ordering() bool
	Challenge(token string) (string, bool)
}

// ProjectIssuer is an Issuer that also serves a project's certificates: one cm
// orders for exactly the names a deployment declares, once their zones are proven
// the project's, or one uploaded to it. services/cm's Certificates is one.
type ProjectIssuer interface {
	ForCertificate(ctx context.Context, d cm.Declared) (tls.Certificate, error)
}

// Logger is where this service says why a route could not be served: a stranger
// is told only 502 or 504, and the operator the reason.
type Logger interface {
	Warnf(format string, args ...any)
}

func (c Config) withDefaults() (Config, error) {
	if c.MaxHosts == 0 {
		c.MaxHosts = DefaultMaxHosts
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.MaxBody == 0 {
		c.MaxBody = DefaultMaxBody
	}
	if c.CacheBudget == 0 {
		c.CacheBudget = DefaultCacheBudget
	}
	switch {
	case c.MaxHosts < 1:
		return Config{}, fmt.Errorf("gateway: %d hosts: a table that holds nothing asks on every request", c.MaxHosts)
	case c.Timeout <= 0:
		return Config{}, fmt.Errorf("gateway: timeout %s: a request needs a budget", c.Timeout)
	case c.MaxBody < 1:
		return Config{}, fmt.Errorf("gateway: %d bytes: a body limit of nothing refuses every request with a body", c.MaxBody)
	case c.CacheBudget < 1:
		return Config{}, fmt.Errorf("gateway: %d bytes: a cache budget of nothing keeps nothing", c.CacheBudget)
	}
	return c, nil
}
