//go:build dreaming && docker_integration

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/assert"
	"github.com/taubyte/tau/services/builder"
	cm "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/cm/cmtest"

	"github.com/taubyte/tau/pkg/certificate/acme/acmetest"
	"github.com/taubyte/tau/pkg/containers"

	"github.com/taubyte/tau/pkg/clients/git/drivers"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/instance/dream/corpustest"
	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/pkg/invoke"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/auth"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker/engine"
	"github.com/taubyte/tau/tools/tau/internal/api"
	"github.com/taubyte/tau/tools/tau/internal/config"
	"github.com/taubyte/tau/tools/tau/internal/project"
)

// Every project under instance/dream/projects/ goes through both ways a project reaches
// a cloud, and the cloud builds it either way: `tau ci run` follows the build of the
// commit pushed to its forge, and the cloud builds the developer's folder committed
// into its mirror, the folder a dream project is linked to. Each must deploy and
// serve, a refused project must be refused by name both ways, and `tau build` on
// this machine must plan the recipes the cloud built. corpustest lays a project out
// with its sources.

// assemble is a corpus project as the repository it is pushed as.
func assemble(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, corpustest.Assemble(corpustest.Dir(name), dir))
	return dir
}

// layout is how a corpus cloud spreads the services it ships over its nodes.
type layout int

const (
	// together is every service but plm and forge on one node, with a container
	// daemon to build and run in, and plm and forge on a second.
	together layout = iota
	// apart is each service on a node of its own, so a service reaches every other
	// over the network, and a project works only if none leans on one beside it.
	apart
)

// shapes is what each node runs, by node; nil leaves a node what its config says.
func (l layout) shapes() [][]string {
	if l == together {
		return [][]string{nil, {service.PLM, service.Forge}}
	}
	var out [][]string
	for _, name := range dream.Names(dream.Shipped{}) {
		out = append(out, []string{name})
	}
	return out
}

// node is the index of the node running name: the first whose shape names it, else
// the first, which runs what its config says.
func (l layout) node(name string) int {
	for i, s := range l.shapes() {
		if slices.Contains(s, name) {
			return i
		}
	}
	return 0
}

// serving is the nodes a corpus test asks, by what each runs: the gateway the
// internet reaches, the worker it invokes and reads artifacts through, dns, and
// the manifests a project is published to.
type serving struct {
	gateway, worker, dns, manifests *dream.Node
	// roots trusts what the CA issues that a cloud ordering its own names'
	// certificates orders from.
	roots *x509.CertPool
}

// cloud is a development cloud that builds, its services laid out as l says. It
// answers where the CLI reaches it and the nodes that serve.
func cloud(t *testing.T, f *fake.Served, l layout, configure func(*instance.Config)) (at, *serving) {
	t.Helper()
	var err error
	forges, err = f.Registry(forge.Policy{AllowInsecureCallback: true})
	require.NoError(t, err)
	t.Cleanup(func() { forges = nil })
	hash, err := auth.HashAdminPassword(adminPassword)
	require.NoError(t, err)

	shapes := l.shapes()
	u, err := dream.Start(t.Context(), strings.ReplaceAll(t.Name(), "/", "-"), dream.Config{
		Copies:    len(shapes),
		Container: containers.Docker,
		Genesis:   map[string]map[string]string{auth.Descriptor.Name: {auth.AdminSecret: hash}},
		Configure: func(index int, c *instance.Config) {
			c.CloudFqdn = e2eCloud
			c.Forges = []drivers.Forge{{Host: f.Host(), Driver: drivers.GitHub, HostKeys: []string{f.HostKey()}, CA: f.CA()}}
			c.SetSection(service.Auth, admin(t, *c))
			if configure != nil {
				configure(c)
			}
			if shape := shapes[index]; shape != nil {
				c.Services = shape
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	running := func(name string) *dream.Node {
		n, ok := u.Node(u.Pids()[l.node(name)])
		require.True(t, ok)
		return n
	}
	return doors(t, u, l.node(service.Auth), l.node(service.PLM), l.node(service.Control), l.node(service.Forge)), &serving{
		gateway: running(service.Gateway), worker: running(service.Worker),
		dns: running(service.DNS), manifests: running(service.Manifests),
	}
}

// probe is something a deployed project must answer, and what it answers: a
// request through the gateway when a host is named, an invocation of the named
// function on the worker otherwise, or a DNS question.
type probe struct {
	host     string
	function string
	// kind is the invoked resource's kind; zero is a function.
	kind string
	dns  string
	// environment is the deployment an invocation asks; zero is prod.
	environment string
	// proxy is a proxy's name, reached as a client would: the SRV name the cloud
	// gave it (`tau domain srv`), its SRV records, then a raw connection to what a
	// record names, HTTP spoken over it.
	proxy string

	method, path, body string
	// status is the answer's, or closedUnanswered for a proxy that hangs up.
	status   int
	answer   string
	contains string
	// empty says the answer has no body, which a zero answer cannot say.
	empty bool
	// budget is how long the cloud may take to start answering; zero is two
	// minutes.
	budget time.Duration
	// roots asks host over TLS, of the handshake the gateway's node answers,
	// trusting only these: an answer at all says the certificate is theirs.
	roots *x509.CertPool
	// mail speaks SMTP to proxy rather than HTTP, and sends one message once the
	// session is upgraded with STARTTLS; it answers 250 when the message was taken.
	mail bool
	// spread asks host over a socket, as the internet does, and is how long at least
	// its answer takes from first byte to last: one the gateway held whole arrives
	// at once. trailer is a trailer the answer must end with.
	spread  time.Duration
	trailer string
}

// corpusCase is one project: what proves it deployed, or why it is refused.
type corpusCase struct {
	name   string
	probes []probe
	// refused is the reason both ways must name.
	refused string
	// prepare runs once the project is linked, before either build.
	prepare func(t *testing.T, work string)
	// region is the one region the cloud is, for a project that says where
	// it runs; empty is a cloud of one unnamed region.
	region string
	// from writes the project somewhere other than instance/dream/projects and
	// answers where; nil assembles the corpus project the name names.
	from func(t *testing.T) string
	// after is the case this one is a later commit of: its files become that
	// project's config repository's next commit, and nothing new is linked. A
	// refused one leaves the commit before it running.
	after string
	// deployed runs once the cloud's own build succeeded, before anything is asked
	// of the deployment.
	deployed func(t *testing.T, work string)
	// issuing has the cloud order its own names' certificates, answering with
	// wildcards, from a CA of the test's own that proves them by DNS-01 through the
	// cloud's dns: a proxy answers the name the cloud gave it with its deployment's.
	issuing bool
}

func (c corpusCase) repo() string {
	return strings.NewReplacer("/", "-", "_", "-").Replace(c.name)
}

// codeRepo is a repository a corpus project's resource is built from, as
// `source.git` names it: the crate at the source's path, and the world.
type codeRepo struct {
	key  repokey.Key
	dir  string
	path string
}

// codeRepos rewrites each `source.git` in the assembled project to the forge
// the cloud serves, and assembles the repository it names.
func codeRepos(t *testing.T, work string, f *fake.Served) []codeRepo {
	t.Helper()
	codes, err := corpustest.CodeOf(work)
	require.NoError(t, err)
	out := make([]codeRepo, 0, len(codes))
	for _, c := range codes {
		key := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: c.Name}
		s, err := forges.For(key, f.Token())
		require.NoError(t, err)
		addr, err := s.CloneAddress(key, forge.HTTPS)
		require.NoError(t, err)
		require.NoError(t, filepath.WalkDir(work, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(p) != ".yaml" {
				return err
			}
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(p, []byte(strings.ReplaceAll(string(body), c.URL, addr.URL)), 0o644)
		}))
		dir := t.TempDir()
		require.NoError(t, c.Assemble(dir))
		out = append(out, codeRepo{key: key, dir: dir, path: c.Path})
	}
	return out
}

// pushed commits a code repository and pushes it to the forge, as its author
// would; the config repository is pushed by `tau link --push`.
func pushed(t *testing.T, f *fake.Served, r codeRepo) {
	t.Helper()
	s, err := forges.For(r.key, f.Token())
	require.NoError(t, err)
	addr, err := s.CloneAddress(r.key, forge.HTTPS)
	require.NoError(t, err)
	auth := "Authorization: Basic " + basic(addr.HTTPUsername, f.TokenString())
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "code"}, {"-c", "http.extraHeader=" + auth, "push", "-q", addr.URL, "HEAD:refs/heads/main"}} {
		gitOK(t, r.dir, args...)
	}
}

// recommitted pushes work as the next commit of the config repository key, already
// linked, in place of what it held.
func recommitted(t *testing.T, f *fake.Served, work string, key repokey.Key) {
	t.Helper()
	s, err := forges.For(key, f.Token())
	require.NoError(t, err)
	addr, err := s.CloneAddress(key, forge.HTTPS)
	require.NoError(t, err)
	auth := "Authorization: Basic " + basic(addr.HTTPUsername, f.TokenString())
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "next"}, {"-c", "http.extraHeader=" + auth, "push", "-q", "--force", addr.URL, "HEAD:refs/heads/main"}} {
		gitOK(t, work, args...)
	}
}

func TestEveryCorpusProjectBuildsBothWays(t *testing.T) {
	everyCorpusProject(t, together)
}

// EACH SERVICE ON A NODE OF ITS OWN, in one process: what passes here passes with
// every service reaching the others over the network.
func TestEveryCorpusProjectRunsWithEachServiceOnItsOwnNode(t *testing.T) {
	everyCorpusProject(t, apart)
}

func everyCorpusProject(t *testing.T, l layout) {
	for _, c := range corpus {
		name := c.name
		if c.region != "" {
			name += "@" + c.region
		}
		t.Run(name, func(t *testing.T) { bothWays(t, l, c) })
	}
}

var corpus = []corpusCase{
	{name: "with/function/wasm", probes: []probe{
		{host: "hello.example.com", method: http.MethodGet, path: "/", status: 200},
		{host: "hello.example.com", method: http.MethodPost, path: "/orders", status: 201},
	}},
	// THE WARP TIER answers in JavaScript with the method and the body, from a bundle the
	// author's build made and the platform packed.
	{name: "with/function/js", probes: []probe{
		{host: "js.example.com", method: http.MethodPost, path: "/", body: "ping", status: 200, answer: "POST ping"},
		{host: "js.example.com", method: http.MethodGet, path: "/orders", status: 200, answer: "GET "},
	}},
	// THE SAME FUNCTION IN PYTHON, on the same tier: an entry module that imports
	// another beside it, the two packed from the entry's directory.
	{name: "with/function/python", probes: []probe{
		{host: "py.example.com", method: http.MethodPost, path: "/", body: "ping", status: 200, answer: "POST ping"},
		{host: "py.example.com", method: http.MethodGet, path: "/orders", status: 200, answer: "GET "},
	}},
	// A BUILD READS A SECRET through the helper, set the way a developer sets one: both
	// builds bake in the fingerprint of the value set, and neither has it in its
	// environment. A function of the same package reads it at the call, through the
	// vault module.
	{name: "with/package/vault", prepare: func(t *testing.T, work string) {
		t.Setenv("TAU_SECRET_SIGNING_KEY", signingKey)
		ok(t, "secrets", "set", "signing-key", signingKey, "--dir", work, "--env", "prod")
	}, probes: []probe{
		{host: "vault.example.com", method: http.MethodGet, path: "/", status: 200, answer: fingerprintOf(signingKey)},
		{host: "reader.example.com", method: http.MethodGet, path: "/", status: 200, answer: fingerprintOf(signingKey)},
	}},
	// TWO ENVIRONMENTS ONE BRANCH FEEDS build a commit once each, with the value each
	// gives the build, and each runs its own build of it.
	{name: "with/environments/builds", probes: []probe{
		{function: "greeter", method: http.MethodGet, path: "/", status: 200, answer: "hello from prod"},
		{environment: "staging", function: "greeter", method: http.MethodGet, path: "/", status: 200, answer: "hello from staging"},
	}},
	// AN ENVIRONMENT KEEPING TWO BUILDS OF EACH RESOURCE runs the one it built.
	{name: "with/artifacts/versions", probes: []probe{
		{function: "answer", method: http.MethodPost, path: "/", body: "ping", status: 200, answer: "POST ping"},
	}},
	// THREE WEBSITES, EACH ON A NAME OF ITS OWN, compiled into the gateway that serves its
	// package's files: the static one answers a directory with its index and a path it
	// lacks with its own page and 404, the single-page app at /docs answers every route
	// under it with its one page, and a static site naming no not-found page answers a
	// bare 404 though its files hold one.
	{name: "with/website", probes: []probe{
		{host: "www.example.com", method: http.MethodGet, path: "/", status: 200, answer: "<h1>home</h1>"},
		{host: "www.example.com", method: http.MethodHead, path: "/", status: 200, empty: true},
		{host: "www.example.com", method: http.MethodGet, path: "/guide", status: 200, answer: "<h1>guide</h1>"},
		{host: "www.example.com", method: http.MethodGet, path: "/guide/", status: 200, answer: "<h1>guide</h1>"},
		{host: "www.example.com", method: http.MethodGet, path: "/nope", status: 404, answer: "<h1>gone</h1>"},
		{host: "plain.example.com", method: http.MethodGet, path: "/", status: 200, answer: "<h1>home</h1>"},
		{host: "plain.example.com", method: http.MethodGet, path: "/nope", status: 404, empty: true},
		{host: "docs.example.com", method: http.MethodGet, path: "/docs/", status: 200, answer: "<div id=docs></div>"},
		{host: "docs.example.com", method: http.MethodGet, path: "/docs/guide/intro", status: 200, answer: "<div id=docs></div>"},
		{host: "www.example.com", method: http.MethodPost, path: "/", status: 405},
	}},
	// ONE HOST, A FUNCTION ON EACH TIER: the componentized one says it is js
	// compiled to wasm, and the packed one answers on the js tier.
	{name: "with/function/runtimes", probes: []probe{
		{host: "both.example.com", method: http.MethodPost, path: "/js", body: "ping", status: 200, answer: "POST ping"},
		{host: "both.example.com", method: http.MethodPost, path: "/wasm", body: "ping", status: 200, answer: "js POST /wasm ping"},
	}},
	{name: "with/languages", probes: languageProbes},
	// THE STARTER is what `tau init` writes, and nothing but that: it builds
	// from the source init ships and answers.
	{name: "starter", from: initialised, probes: []probe{
		{function: "hello", method: http.MethodGet, path: "/orders", status: 200, answer: "hello from /orders\n"},
	}},
	{name: "with/component", probes: []probe{
		{host: "shared.example.com", method: http.MethodGet, path: "/", status: 200},
	}},
	{name: "with/bus", probes: []probe{
		{host: "live.example.com", method: http.MethodPost, path: "/broadcast/live/", body: "deploy finished", status: 204},
	}},
	{name: "with/cache/authorizer", probes: []probe{
		{function: "reacher", method: http.MethodPost, path: "/put/sessions/a", body: "alice", status: 204},
		{function: "reacher", method: http.MethodPost, path: "/get/sessions/a", status: 200, answer: "alice"},
	}},
	{name: "with/cache/crdt", probes: []probe{
		{function: "cacher", method: http.MethodPost, path: "/roundtrip/sessions/user:1", body: "alice", status: 200, answer: "alice"},
	}},
	{name: "with/channel/function", probes: []probe{
		{function: "dialer", method: http.MethodPost, path: "/dial/reserve", body: "hello", status: 200},
	}},
	// A CHANNEL'S END REACHES THE CONTAINER: echo hangs up only once it has read to
	// the end of the request, so it answers only a dialer whose end got there.
	{name: "with/channel/service", probes: []probe{
		{function: "dialer", method: http.MethodPost, path: "/dial/reserve", body: "GET /tau-corpus HTTP/1.0\r\nHost: whoami\r\n\r\n", status: 200, contains: "GET /tau-corpus ", budget: 3 * time.Minute},
		{function: "dialer", method: http.MethodPost, path: "/dial/echo", body: "to the end\nof the request\n", status: 200, answer: "hello to the end\nhello of the request\n", budget: 3 * time.Minute},
	}},
	{name: "with/service", probes: []probe{
		{host: "whoami.example.com", method: http.MethodGet, path: "/tau-corpus", status: 200, contains: "GET /tau-corpus", budget: 3 * time.Minute},
	}},
	// A STATELESS SERVICE, one that mounts nothing, starts on the node a request lands
	// on, asking placement nothing first.
	{name: "with/stateless", probes: []probe{
		{host: "stateless.example.com", method: http.MethodGet, path: "/tau-corpus", status: 200, contains: "GET /tau-corpus", budget: 3 * time.Minute},
	}},
	// A SERVICE MOUNTING A VOLUME is stateful: its first instance waits for
	// placement's grant, and starts with the volume's directory mounted.
	{name: "with/volume", probes: []probe{
		{host: "volume.example.com", method: http.MethodGet, path: "/tau-corpus", status: 200, contains: "GET /tau-corpus", budget: 3 * time.Minute},
	}},
	// AN IMAGE THE CLOUD BUILT FROM A DOCKERFILE, kept in the registry and loaded by the
	// worker: the page, and the file the build's argument wrote, from the stage named.
	{name: "with/package/dockerfile", probes: []probe{
		{host: "site.example.com", method: http.MethodGet, path: "/", status: 200, answer: "built from a Dockerfile\n", budget: 3 * time.Minute},
		{host: "site.example.com", method: http.MethodGet, path: "/greeting.txt", status: 200, answer: "hello from a Dockerfile\n", budget: 3 * time.Minute},
	}},
	// A PROXY'S SERVICE is reached as a client reaches it: its SRV record names the
	// host and port, and a raw connection there reaches the container.
	{name: "with/proxy/raw", probes: []probe{
		{proxy: "raw", method: http.MethodGet, path: "/tau-corpus", status: 200, contains: "GET /tau-corpus", budget: 3 * time.Minute},
	}},
	// AN AUTHORIZER asked about each connection carries one proxy's and refuses the
	// other's, both onto the one service: the first carried is what makes the second
	// closed connection a refusal.
	{name: "with/proxy/authorizer", probes: []probe{
		{proxy: "open", method: http.MethodGet, path: "/tau-corpus", status: 200, contains: "GET /tau-corpus", budget: 3 * time.Minute},
		{proxy: "mute", method: http.MethodGet, path: "/tau-corpus", status: closedUnanswered, empty: true},
	}},
	// A STARTTLS PROXY speaks SMTP's opening itself, refuses a message in the clear,
	// and carries the session to the mail server once the client has upgraded it.
	{name: "with/proxy/starttls", issuing: true, probes: []probe{
		{proxy: "mail", mail: true, status: 250, budget: 3 * time.Minute},
	}},
	{name: "with/worker/container", probes: []probe{
		{kind: "worker", function: "exporter", method: http.MethodPost, path: "/", body: "echo rows=$((40+2))", status: 200, contains: "rows=42", budget: 3 * time.Minute},
	}},
	// A WORKER ON THE WARP TIER, in each language it runs, handed what it is
	// invoked with as a request's body.
	{name: "with/worker/js", probes: []probe{
		{kind: "worker", function: "answerer", method: http.MethodPost, path: "/", body: "ping", status: 200, answer: "POST ping"},
	}},
	{name: "with/worker/python", probes: []probe{
		{kind: "worker", function: "answerer", method: http.MethodPost, path: "/", body: "ping", status: 200, answer: "POST ping"},
	}},
	{name: "with/cron/queue"},
	{name: "with/cron/skip"},
	{name: "with/database/distributed/kv/crdt", probes: []probe{
		{host: "keep.example.com", method: http.MethodPost, path: "/kv-put/sessions/token-1", body: "body", status: 204},
		{host: "keep.example.com", method: http.MethodGet, path: "/kv-get/sessions/token-1", status: 200, answer: "body"},
	}},
	{name: "with/database/distributed/kv/crdt-b", probes: []probe{
		{host: "keepb.example.org", method: http.MethodPost, path: "/kv-put/sessions/token-1", body: "body", status: 204},
	}},
	{name: "with/database/distributed/kv/raft", probes: []probe{
		{host: "ledger.example.com", method: http.MethodPost, path: "/kv-put/ledger/entry-1", body: "body", status: 204, budget: 3 * time.Minute},
	}},
	{name: "with/database/distributed/kv/raft-b", probes: []probe{
		{host: "ledgerb.example.org", method: http.MethodPost, path: "/kv-put/ledger/entry-1", body: "body", status: 204, budget: 3 * time.Minute},
	}},
	{name: "with/database/distributed/sql/crdt", probes: []probe{
		{function: "keeper", method: http.MethodPost, path: "/query/ledger", body: "SELECT 1", status: 200},
	}},
	// An external database needs a server this cloud lacks
	// (test-external-databases serves it); here it deploys, builds and resolves.
	{name: "with/database/mysql/sql"},
	{name: "with/database/postgres/sql"},
	{name: "with/dns", probes: []probe{
		{dns: "geo.example.com", status: 200, contains: "203.0.113.9"},
	}},
	{name: "with/gateway/router", probes: []probe{
		{host: "routed.example.com", method: http.MethodPost, path: "/whoami", body: "body", status: 200, contains: "/prod/function/saw-whoami"},
		{host: "routed.example.com", method: http.MethodPost, path: "/answer", status: http.StatusFound},
	}},
	// A ROUTE ONTO A PORT carries HTTP as it comes: four events a second apart reach
	// the client a second apart, ended by the trailer the container sent after them,
	// and a body reaches the container as it was sent, which httpbin echoes in base64
	// as it has no declared type.
	{name: "with/gateway/port", probes: []probe{
		{host: "httpbin.example.com", method: http.MethodPost, path: "/anything", body: "carried as it was sent", status: 200, contains: "base64,Y2FycmllZCBhcyBpdCB3YXMgc2VudA==", budget: 3 * time.Minute},
		{host: "httpbin.example.com", method: http.MethodGet, path: "/sse?count=4&duration=3s", status: 200, contains: `"id":3`, spread: 1500 * time.Millisecond, trailer: "Server-Timing"},
	}},
	{name: "with/storage/object", probes: []probe{
		{function: "cacher", method: http.MethodPost, path: "/obj-put/receipts/2026/01", body: "a receipt", status: 200},
	}},
	{name: "with/stream/distributed", probes: []probe{
		{function: "cacher", method: http.MethodPost, path: "/publish/orders/", body: "order:1", status: 204},
	}},
	{name: "with/sync/log", probes: []probe{
		{function: "cacher", method: http.MethodPost, path: "/append/audit/", body: "one", status: 200, budget: 3 * time.Minute},
	}},
	{name: "with/sync/queue", probes: []probe{
		{function: "cacher", method: http.MethodPost, path: "/send/jobs/order-1", body: "ship it", status: 204, budget: 3 * time.Minute},
	}},
	{name: "with/views", region: "region-1", probes: []probe{
		{host: "regional.example.com", method: http.MethodGet, path: "/", status: 200},
	}},
	{name: "with/placement", region: "region-1"},
	{name: "with/regions/topologies", region: "region-3"},
	// THE EDGE in front of an origin running beside it: each region answers on its own.
	{name: "with/regions/edge", region: "region-1", probes: []probe{
		{host: "www.example.com", method: http.MethodGet, path: "/", status: 200},
	}},
	{name: "with/regions/edge", region: "region-2", probes: []probe{
		{host: "www.example.com", method: http.MethodGet, path: "/", status: 200},
	}},
	// A CLOUD OF ONE UNNAMED REGION serves no project that names its regions,
	// and says which.
	{name: "with/placement", refused: "which this build does not serve"},
	{name: "refused/service/noartifact", refused: "is of type oci and names no image and no build"},
	{name: "refused/package/imagebysteps", refused: "package/api-code is an image built by steps, and an image is built from a Dockerfile"},
	{name: "refused/package/dockerfilesecrets", refused: "package/site-code is built from a Dockerfile and granted secrets, which its RUN cannot read"},
	{name: "refused/environments/missing", refused: "declares no environments"},
	{name: "refused/environments/unfed", refused: "environment staging is fed by no branch and no tag"},
	{name: "refused/environments/tagformat", refused: `environment production: tag format "v[0-9"`},
	{name: "refused/function/noruntime", refused: "attribute type has an empty key: write one of wasm, warp, oci or assets"},
	{name: "refused/function/unknownruntime", refused: "unknown key 'nodejs'"},
	{name: "refused/reference/outward", refused: `no package named "hello-code" in /eu`},
	{name: "refused/reference/nowhere", refused: `no package named "hello-code" in /eu`},
	{name: "refused/warp/nolanguage", refused: "required attribute 'warp/language'"},
	{name: "refused/warp/noentry", refused: "required attribute 'warp/entry'"},
	{name: "refused/warp/mismatch", refused: "is written in python and its entry is main.js"},
	{name: "refused/warp/twotypes", refused: "only one may be set"},
	{name: "refused/views/across", region: "region-2", refused: `reaches cache/sessions-r1, which does not run in "region-2" where this does`},
	// A NAMESPACE SAYS WHERE AND HOW: what serves reaches what serves, and nothing
	// reaches into another namespace's regions.
	{name: "refused/regions/standby", region: "region-2", refused: `reaches cache/sessions, which only stands by in "region-2" where this serves`},
	{name: "refused/regions/elsewhere", region: "region-2", refused: `reaches function/api, which does not run in "region-2" where this does`},
	{name: "refused/regions/guard", region: "region-2", refused: `reaches function/doorman, which does not run in "region-2" where this does`},
	{name: "refused/website/notfiles", refused: "serves package module, which is of type wasm"},
	{name: "refused/sync/ops", refused: "asks to append sync/jobs, which is a queue and has receive, send"},
	{name: "refused/sync/deadletter", refused: "hands what gives up to sync/audit, which is a log"},
}

// signingKey is with/package/vault's secret, and fingerprintOf what its build bakes in.
const signingKey = "sk_build_1"

func fingerprintOf(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

// languageProbes asks every function of with/languages, each built by the
// published image for its language, and expects its language's name back with
// what it was sent.
var languageProbes = func() []probe {
	var out []probe
	for _, l := range [][2]string{
		{"rust", "rust"}, {"c", "c"}, {"cpp", "c++"}, {"python", "python"}, {"js", "js"},
		{"typescript", "typescript"}, {"csharp", "csharp"}, {"tinygo", "tinygo"}, {"golang", "go"},
	} {
		out = append(out, probe{function: l[0], method: http.MethodPost, path: "/echo", body: "ping", status: 200, answer: l[1] + " POST /echo ping"})
	}
	return out
}()

// initialised is a project as `tau init` writes it.
func initialised(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	r := tau("init", "starter", "--dir", dir)
	require.Equal(t, 0, r.code, "tau init\nstdout: %s\nstderr: %s", r.stdout, r.stderr)
	return dir
}

type built struct {
	Built []builtResource `json:"built"`
}

type builtResource struct {
	Environment, Kind, Name, ID, Recipe string
}

// underTest is a cloud a developer is signed in to, at a forge it serves, and the
// projects its cases linked, by case.
type underTest struct {
	f       *fake.Served
	cloud   at
	serving *serving
	linked  map[string]linkedProject
}

// linkedProject is a project a case linked: its id, its config repository, and the
// link its directory holds.
type linkedProject struct {
	id   string
	repo repokey.Key
	link []byte
}

// signedIn starts a forge and a cloud laid out as l says, and signs in to it.
func signedIn(t *testing.T, l layout, configure func(*instance.Config)) *underTest {
	t.Helper()
	t.Setenv(config.EnvPath, filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv(config.EnvToken, "")
	t.Setenv(config.EnvCloud, "")
	gitEnv(t)

	f, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	cloud, serving := cloud(t, f, l, configure)

	signUp(t, cloud, f, "")
	return &underTest{f: f, cloud: cloud, serving: serving, linked: map[string]linkedProject{}}
}

func bothWays(t *testing.T, l layout, c corpusCase) {
	var authority *acmetest.CA
	if c.issuing {
		authority = acmetest.Start(t, acmetest.Config{})
	}
	u := signedIn(t, l, func(cfg *instance.Config) {
		if c.region != "" {
			cfg.Region = c.region
		}
		if authority != nil {
			cfg.SetSection(service.CM, cm.Config{Certificate: cm.CertificateConfig{ACME: authority.ACME(), Wildcard: true}})
		}
	})
	if authority != nil {
		// THE CA IS TOLD THE CLOUD'S DNS once it is up, and proves by DNS-01 alone:
		// its HTTP-01 port is one nothing serves.
		authority.Validate(1, dnsOf(t, u.serving.dns))
		u.serving.roots = authority.Roots(t)
	}
	u.bothWays(t, c)
}

// dnsOf is where the node answers dns over tcp, which is how a CA asks.
func dnsOf(t *testing.T, n *dream.Node) string {
	t.Helper()
	for _, a := range n.DNSAddrs() {
		if tcp, ok := a.(*net.TCPAddr); ok {
			return tcp.String()
		}
	}
	t.Fatal("the dns node serves no dns over tcp")
	return ""
}

func (u *underTest) bothWays(t *testing.T, c corpusCase) {
	f, serving := u.f, u.serving

	var work string
	if c.from != nil {
		work = c.from(t)
	} else {
		work = assemble(t, c.name)
	}
	code := codeRepos(t, work, f)
	configRepo := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: c.repo()}
	var id string
	if c.after != "" {
		prior, ok := u.linked[c.after]
		require.True(t, ok, "%s runs after %s, which linked nothing", c.name, c.after)
		id, configRepo = prior.id, prior.repo
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(work, config.LinkFile)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(work, config.LinkFile), prior.link, 0o600))
		recommitted(t, f, work, configRepo)
	} else {
		id = made(t, work, strings.ToLower(c.repo()))
		until(t, "link", func() result {
			return tau("link", "--create", "--push", "--dir", work, configRepo.String(), "-o", "json")
		})
	}
	link, err := os.ReadFile(filepath.Join(work, config.LinkFile))
	require.NoError(t, err)
	u.linked[c.name] = linkedProject{id: id, repo: configRepo, link: link}
	if len(code) > 0 {
		args := []string{"link", "--create", "--dir", work, "-o", "json"}
		for _, r := range code {
			args = append(args, r.key.String())
		}
		until(t, "link", func() result { return tau(args...) })
	}
	linked := []repokey.Key{configRepo}
	for _, r := range code {
		linked = append(linked, r.key)
	}
	defer unlinked(t, u.cloud.u, linked...)
	u.cloud.proven(t, f.Forge, id, linked...)
	for _, r := range code {
		pushed(t, f, r)
	}
	if c.prepare != nil {
		c.prepare(t, work)
	}
	var prior manifests.Pointer
	if c.after != "" {
		prior, err = serving.manifests.Manifests().Local().Resolve(t.Context(), id, "prod")
		require.NoError(t, err)
	}

	// THE CLOUD'S OWN BUILD OF EACH PUSHED COMMIT FIRST. The forge reads a proven
	// link's heads and builds the commit it finds, and a push's job is one per
	// commit, so `tau ci run` follows that build rather than starting another.
	// Waiting for it before the folder's build makes the folder's the newest, which
	// is what the deployment runs once both are done.
	ci := tau("ci", "run", "--dir", work, "-o", "json")
	var ran ranJob
	if c.refused != "" {
		require.NotZero(t, ci.code)
		require.NoError(t, json.Unmarshal([]byte(ci.stdout), &ran), ci.stderr)
		require.Equal(t, "failed", ran.Status)
		require.Contains(t, logOf(t, ran.Job), c.refused)

		job, succeeded := fromFolder(t, u.cloud.u, configRepo, work)
		require.False(t, succeeded, "the cloud built a refused project's folder")
		require.Contains(t, logOf(t, job), c.refused)
		if c.after != "" {
			now, err := serving.manifests.Manifests().Local().Resolve(t.Context(), id, "prod")
			require.NoError(t, err)
			require.Equal(t, prior.Object, now.Object, "the commit before the refused one still runs")
			return
		}
		envs, err := serving.manifests.Manifests().Local().Environments(t.Context(), id)
		require.NoError(t, err)
		require.Empty(t, envs, "nothing was published for a refused project")
		return
	}
	jobs := []string{succeededJob(t, "tau ci run", ci)}
	for _, r := range code {
		res := tau("ci", "run", "--dir", r.dir, "--project", id, "--repo", r.key.String(), "-o", "json")
		jobs = append(jobs, succeededJob(t, "tau ci run of "+r.key.String(), res))
	}
	if c.deployed != nil {
		c.deployed(t, work)
	}
	for _, p := range c.probes {
		answered(t, serving, id, work, p)
	}

	// THE CLOUD BUILDS THE FOLDER TOO: a dream project linked to a folder is built
	// from it, committed into the cloud's mirror, in place of its forge.
	folder := make([]string, 0, len(linked))
	job, succeeded := fromFolder(t, u.cloud.u, configRepo, work)
	require.True(t, succeeded, "the cloud's build of the folder: %s", logOf(t, job))
	folder = append(folder, job)
	for _, r := range code {
		job, succeeded := fromFolder(t, u.cloud.u, r.key, r.dir)
		require.True(t, succeeded, "the cloud's build of %s's folder: %s", r.key, logOf(t, job))
		folder = append(folder, job)
	}
	for _, p := range c.probes {
		answered(t, serving, id, work, p)
	}

	// THIS MACHINE PLANS WHAT THE CLOUD BUILT: `tau build` builds the same recipes
	// for the same resources, and publishes nothing. The bytes are the toolchain's
	// business.
	local := tau("build", work, "-o", "json")
	require.Equal(t, 0, local.code, "tau build\nstdout: %s\nstderr: %s", local.stdout, local.stderr)
	var here []built
	var b built
	require.NoError(t, json.Unmarshal([]byte(local.stdout), &b))
	here = append(here, b)
	for _, r := range code {
		res := tau("build", r.dir, "--project", id, "--repo", r.key.String(), "-o", "json")
		require.Equal(t, 0, res.code, "tau build of %s\nstdout: %s\nstderr: %s", r.key, res.stdout, res.stderr)
		var b built
		require.NoError(t, json.Unmarshal([]byte(res.stdout), &b))
		require.NotEmpty(t, b.Built, "%s builds something", r.key)
		here = append(here, b)
	}

	fromFolders, cloned := map[string]string{}, map[string]string{}
	recipes := 0
	for i, b := range here {
		forged, folded := logOf(t, jobs[i]), logOf(t, folder[i])
		for _, x := range b.Built {
			recipes++
			line := fmt.Sprintf("building %s/%s for %s (recipe %s)", x.Kind, x.Name, x.Environment, x.Recipe)
			require.Contains(t, forged, line, "the cloud planned, from its forge, the recipe this machine built")
			require.Contains(t, folded, line, "and from the folder")
		}
		maps.Copy(fromFolders, assetsOf(t, folder[i]))
		maps.Copy(cloned, assetsOf(t, jobs[i]))
	}
	require.ElementsMatch(t, slices.Collect(maps.Keys(fromFolders)), slices.Collect(maps.Keys(cloned)),
		"the cloud built the same resources from its forge and from the folder")
	require.Len(t, cloned, recipes, "one artifact per recipe")

	// Each deployment runs every resource it built at the commit the newest build built,
	// as its own environment built it.
	environments, err := serving.manifests.Manifests().Local().Environments(t.Context(), id)
	require.NoError(t, err)
	require.Contains(t, environments, "prod")
	for _, environment := range environments {
		deployment := manifests.Deployment{Project: id, Environment: environment}
		compiled, err := serving.manifests.Manifests().Local().Resolve(t.Context(), id, environment)
		require.NoError(t, err)
		object, err := serving.manifests.Manifests().Local().Object(t.Context(), compiled.Object)
		require.NoError(t, err)
		p, err := specs.Load(object)
		require.NoError(t, err)
		// READ AS THE WORKER READS IT: the revision it holds names the commit, and the
		// registry the artifact the deployment's environment kept under it.
		for _, b := range p.Buildables() {
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				_, at, err := serving.worker.Worker().At(t.Context(), deployment)
				require.NoError(c, err)
				cid, err := serving.worker.Artifacts().Artifact(t.Context(), engine.ArtifactOf(deployment, at, b.ID))
				require.NoError(c, err, "%s: package/%s", environment, b.Name)
				require.Equal(c, fromFolders[environment+"/"+b.ID], cid, "%s: the folder's, the newest build", environment)
			}, time.Minute, 50*time.Millisecond)
		}
	}
}

// fromFolder is dir committed as the newest of key's main in the cloud's mirror,
// the folder a dream project is linked to, and built there: the push's job, and
// whether everything it queued succeeded.
func fromFolder(t *testing.T, u *dream.Cloud, key repokey.Key, dir string) (string, bool) {
	t.Helper()
	commit, err := u.Commit(key.String(), "main", dir)
	require.NoError(t, err)
	outs, err := u.Build(t.Context(), dream.Push{Repository: key.String(), Ref: "refs/heads/main", Commit: commit})
	require.NoError(t, err)
	require.Len(t, outs, 1, "%s is one project's", key)
	succeeded := outs[0].Plan.GetStatus() == plmv1.JobStatus_JobStatusSuccess
	for _, job := range outs[0].Environments {
		succeeded = succeeded && job.GetStatus() == plmv1.JobStatus_JobStatusSuccess
	}
	return outs[0].Plan.GetId(), succeeded
}

// unlinked returns each repository to its forge: the mirror holds no folder for
// it, so the next case's push of it is cloned from the forge.
func unlinked(t *testing.T, u *dream.Cloud, keys ...repokey.Key) {
	for _, key := range keys {
		if err := os.RemoveAll(filepath.Join(u.Mirror(), filepath.FromSlash(key.String()))); err != nil {
			t.Error(err)
		}
	}
}

// assetsOf is a job's artifacts, by the key its record files them under.
func assetsOf(t *testing.T, job string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, view := range builtBy(t, job) {
		maps.Copy(out, view.Built)
	}
	return out
}

// jobView is what `tau job -o json` says of a job.
type jobView struct {
	Built       map[string]string `json:"asset_cid"`
	Environment string            `json:"environment"`
	Children    []string          `json:"children"`
	Reason      string            `json:"reason"`
	ID          string            `json:"id"`
}

func viewOf(t *testing.T, job string) jobView {
	t.Helper()
	var view jobView
	require.NoError(t, json.Unmarshal([]byte(ok(t, "job", "-o", "json", "--", job)), &view))
	return view
}

// builtBy is the environment jobs a push's job stands for: the plan's children, or
// the job itself when it builds an environment.
func builtBy(t *testing.T, job string) []jobView {
	t.Helper()
	view := viewOf(t, job)
	if view.Environment != "" {
		return []jobView{view}
	}
	out := make([]jobView, 0, len(view.Children))
	for _, child := range view.Children {
		out = append(out, viewOf(t, child))
	}
	return out
}

// logOf is what a push's job said: its plan's reason when it failed, and each
// environment job's log.
func logOf(t *testing.T, job string) string {
	t.Helper()
	said := viewOf(t, job).Reason
	for _, view := range builtBy(t, job) {
		said += ok(t, "logs", "--", view.ID)
	}
	return said
}

// ranJob is what `tau ci run -o json` says of the job it followed.
type ranJob struct{ Job, Status string }

// succeededJob is the job a `tau ci run` followed, which had to succeed: a failed
// one fails the test with what the job said.
func succeededJob(t *testing.T, what string, res result) string {
	t.Helper()
	var ran ranJob
	require.NoError(t, json.Unmarshal([]byte(res.stdout), &ran), "%s\nstdout: %s\nstderr: %s", what, res.stdout, res.stderr)
	if ran.Status != "success" {
		t.Fatalf("%s: job %s %s\nstderr: %s\n%s", what, ran.Job, ran.Status, res.stderr, logOf(t, ran.Job))
	}
	require.Equal(t, 0, res.code, "%s\nstdout: %s\nstderr: %s", what, res.stdout, res.stderr)
	return ran.Job
}

// answered asks the serving nodes what the internet would, until they answer. work
// is the project's directory, which an author reads the cloud's names from.
func answered(t *testing.T, s *serving, project, work string, p probe) {
	t.Helper()
	budget := p.budget
	if budget == 0 {
		budget = 2 * time.Minute
	}
	var last string
	require.Eventually(t, func() bool {
		status, body, err := ask(t, s, project, work, p)
		if err != nil {
			last = err.Error()
			return false
		}
		last = fmt.Sprintf("%d %s", status, body)
		return status == p.status && (p.answer == "" || body == p.answer) && (!p.empty || body == "") && strings.Contains(body, p.contains)
	}, budget, time.Second, "%+v never answered: %s", p, said{&last})
}

func ask(t *testing.T, s *serving, project, work string, p probe) (int, string, error) {
	switch {
	case p.host != "" && p.roots != nil:
		return secured(t, s, p)
	case p.host != "" && p.spread > 0:
		return streamed(t, s, p)
	case p.host != "":
		req := httptest.NewRequest(p.method, "http://"+p.host+p.path, strings.NewReader(p.body))
		req.Host = p.host
		w := httptest.NewRecorder()
		s.gateway.Handler().ServeHTTP(w, req)
		return w.Code, w.Body.String(), nil
	case p.dns != "":
		return lookup(t, s.dns, p.dns)
	case p.proxy != "":
		return tunneled(t, s, work, p)
	}
	kind := p.kind
	if kind == "" {
		kind = "function"
	}
	environment := p.environment
	if environment == "" {
		environment = "prod"
	}
	res, err := s.worker.Worker().Invoke(t.Context(), specs.Address{Project: project, Environment: environment, Kind: kind, Name: p.function},
		&invoke.Request{Method: p.method, Path: p.path, Body: []byte(p.body)})
	if err != nil {
		return 0, "", err
	}
	return res.Status, string(res.Body), nil
}

// streamed asks host over a socket of its own and answers only an answer that took
// p.spread or longer to arrive after its first byte, and ended with p.trailer.
func streamed(t *testing.T, s *serving, p probe) (int, string, error) {
	edge := httptest.NewServer(s.gateway.Handler())
	defer edge.Close()
	req, err := http.NewRequestWithContext(t.Context(), p.method, edge.URL+p.path, strings.NewReader(p.body))
	if err != nil {
		return 0, "", err
	}
	req.Host = p.host
	res, err := edge.Client().Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()

	var body bytes.Buffer
	if _, err := io.CopyN(&body, res.Body, 1); err != nil {
		return 0, "", err
	}
	first := time.Now()
	if _, err := io.Copy(&body, res.Body); err != nil {
		return 0, "", err
	}
	if took := time.Since(first); took < p.spread {
		return 0, "", fmt.Errorf("%d %s arrived within %s of its first byte, not over %s", res.StatusCode, body.String(), took, p.spread)
	}
	if p.trailer != "" && res.Trailer.Get(p.trailer) == "" {
		return 0, "", fmt.Errorf("%d %s ended without a %s trailer", res.StatusCode, body.String(), p.trailer)
	}
	return res.StatusCode, body.String(), nil
}

// lookup asks the node's own DNS server for name's A record over UDP, the one
// interface a resolver has, and answers 200 and the address when it has one.
func lookup(t *testing.T, n *dream.Node, name string) (int, string, error) {
	r, err := resolverOf(n)
	if err != nil {
		return 0, "", err
	}
	addrs, err := r.LookupHost(t.Context(), name)
	if err != nil {
		return 0, "", err
	}
	return 200, strings.Join(addrs, ","), nil
}

// resolverOf is a resolver asking the node's own DNS server over UDP.
func resolverOf(n *dream.Node) (*net.Resolver, error) {
	var at string
	for _, a := range n.DNSAddrs() {
		if _, ok := a.(*net.UDPAddr); ok {
			at = a.String()
		}
	}
	if at == "" {
		return nil, fmt.Errorf("the node binds no udp dns socket")
	}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", at)
	}}, nil
}

// printedName is what `tau domain srv -o json` and `tau domain generated -o json`
// print.
type printedName struct{ Fqdn string }

// generatedName is the name the cloud gave a resource: its generated label under its
// environment's generated domain, a name in the cloud's own zone.
func generatedName(work, kind, name string) (string, error) {
	p, err := project.Open(work)
	if err != nil {
		return "", err
	}
	id, err := p.IDOf(kind, name)
	if err != nil {
		return "", err
	}
	got := tau("domain", "generated", "--env", "prod", "--dir", work, "-o", "json")
	if got.code != 0 {
		return "", fmt.Errorf("tau domain generated: %s", got.stderr)
	}
	var domain printedName
	if err := json.Unmarshal([]byte(got.stdout), &domain); err != nil {
		return "", err
	}
	return schema.GeneratedLabel(id) + "." + domain.Fqdn, nil
}

// closedUnanswered is the status of a connection the far end closed before it
// answered, which is how a proxy refuses: a raw socket has nowhere to say why.
const closedUnanswered = -1

// closed is an error that says the far end hung up, not that it is still silent.
func closed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// tunneled reaches a proxy as a client would: the SRV name the cloud gave it, its
// SRV records, the address of the host one names, a raw connection to that port,
// and HTTP over it, or mail upgraded on the proxy's own name.
func tunneled(t *testing.T, s *serving, work string, p probe) (int, string, error) {
	r, err := resolverOf(s.dns)
	if err != nil {
		return 0, "", err
	}
	named := tau("domain", "srv", p.proxy, "--env", "prod", "--dir", work, "-o", "json")
	if named.code != 0 {
		return 0, "", fmt.Errorf("tau domain srv %s: %s", p.proxy, named.stderr)
	}
	var srv printedName
	if err := json.Unmarshal([]byte(named.stdout), &srv); err != nil {
		return 0, "", err
	}
	_, srvs, err := r.LookupSRV(t.Context(), "", "", srv.Fqdn)
	if err != nil {
		return 0, "", err
	}
	if len(srvs) == 0 {
		return 0, "", fmt.Errorf("no SRV record at %s", srv.Fqdn)
	}
	addrs, err := r.LookupHost(t.Context(), strings.TrimSuffix(srvs[0].Target, "."))
	if err != nil {
		return 0, "", err
	}
	// The SRV name only finds the port. A client asks for TLS on the proxy's own
	// name, which the cloud's certificate covers.
	var host string
	if p.mail {
		if host, err = generatedName(work, "proxy", p.proxy); err != nil {
			return 0, "", err
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(addrs[0], strconv.Itoa(int(srvs[0].Port))))
	if err != nil {
		return 0, "", err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if p.mail {
		return mailed(conn, host, s.roots)
	}
	req, err := http.NewRequest(p.method, "http://"+srv.Fqdn+p.path, strings.NewReader(p.body))
	if err != nil {
		return 0, "", err
	}
	req.Close = true
	if err := req.Write(conn); err != nil {
		if closed(err) {
			return closedUnanswered, "", nil
		}
		return 0, "", err
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		if closed(err) {
			return closedUnanswered, "", nil
		}
		return 0, "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, "", err
	}
	return res.StatusCode, string(body), nil
}

// mailed sends one message over conn as a mail client does: refused in the clear,
// then taken once the session is upgraded with STARTTLS. The handshake must verify
// against roots for host, answered with its deployment's wildcard.
func mailed(conn net.Conn, host string, roots *x509.CertPool) (int, string, error) {
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return 0, "", err
	}
	defer c.Close()
	if err := c.Hello("corpus.test"); err != nil {
		return 0, "", err
	}
	var refused *textproto.Error
	if err := c.Mail("from@corpus.test"); !errors.As(err, &refused) || refused.Code != 530 {
		return 0, "", fmt.Errorf("a message in the clear was not refused as needing STARTTLS: %v", err)
	}
	_, domain, _ := strings.Cut(host, ".")
	err = c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: roots,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if got := cs.PeerCertificates[0].DNSNames; !slices.Equal(got, []string{"*." + domain}) {
				return fmt.Errorf("the handshake was answered with a certificate for %v, not its deployment's wildcard", got)
			}
			return nil
		}})
	if err != nil {
		return 0, "", err
	}
	if err := c.Mail("from@corpus.test"); err != nil {
		return 0, "", err
	}
	if err := c.Rcpt("to@corpus.test"); err != nil {
		return 0, "", err
	}
	w, err := c.Data()
	if err != nil {
		return 0, "", err
	}
	if _, err := io.WriteString(w, "Subject: corpus\r\n\r\ncarried over TLS\r\n"); err != nil {
		return 0, "", err
	}
	if err := w.Close(); err != nil {
		return 0, "", err
	}
	if err := c.Quit(); err != nil {
		return 0, "", err
	}
	return 250, "", nil
}

// secured asks p over a real handshake with what the gateway's node serves TLS
// with, trusting only p.roots.
func secured(t *testing.T, s *serving, p probe) (int, string, error) {
	srv := httptest.NewUnstartedServer(s.gateway.Handler())
	srv.TLS = s.gateway.TLSConfig()
	srv.StartTLS()
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: p.roots, ServerName: p.host, MinVersion: tls.VersionTLS12}}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), p.method, srv.URL+p.path, strings.NewReader(p.body))
	if err != nil {
		return 0, "", err
	}
	req.Host = p.host
	res, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, "", err
	}
	return res.StatusCode, string(body), nil
}

// selfSigned is a certificate naming names and its key, both PEM, and the pool
// trusting it alone.
func selfSigned(t *testing.T, names ...string) (chain, key []byte, pool *x509.CertPool) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &private.PublicKey, private)
	require.NoError(t, err)
	k, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool = x509.NewCertPool()
	pool.AddCert(leaf)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}), pool
}

// said renders what the last attempt answered when the assertion gives up.
type said struct{ at *string }

func (s said) String() string { return *s.at }

func TestTheDomainCorpusBuildsBothWays(t *testing.T) {
	dns := cmtest.ServeZone(t)
	u := signedIn(t, together, func(c *instance.Config) {
		built := c.Sections[service.Builder].(builder.Config)
		built.Domains.Trusted = false
		c.Sections[service.Builder] = built
		c.Services = append(dream.Running(dream.Shipped{}), service.CM)
		c.SetSection(service.CM, cm.Config{Resolver: dns.Addr})
	})

	claim := func(t *testing.T, work, fqdn string) api.DomainClaim {
		t.Helper()
		var c api.DomainClaim
		require.Eventually(t, func() bool {
			r := tau("domain", "claim", fqdn, "--dir", work, "-o", "json")
			return r.code == 0 && json.Unmarshal([]byte(r.stdout), &c) == nil
		}, 2*time.Minute, time.Second, "a cm node signs a claim once the vault answers")
		return c
	}

	// A PROVIDED CERTIFICATE is the author's, uploaded once its declaration is
	// deployed; until then its name fails its handshakes.
	chain, key, roots := selfSigned(t, "www.given.test")
	uploaded := t.TempDir()
	chainFile, keyFile := filepath.Join(uploaded, "chain.pem"), filepath.Join(uploaded, "key.pem")
	require.NoError(t, os.WriteFile(chainFile, chain, 0o600))
	require.NoError(t, os.WriteFile(keyFile, key, 0o600))
	given := probe{host: "www.given.test", method: http.MethodGet, path: "/", status: 200, roots: roots}
	inClear := probe{host: "www.given.test", method: http.MethodGet, path: "/", status: http.StatusMisdirectedRequest, contains: "provides its own certificate"}

	var owner api.DomainClaim
	for _, c := range []corpusCase{
		{name: "with/domain/apex", prepare: func(t *testing.T, work string) {
			owner = claim(t, work, "shop.test")
			dns.Set(owner.Entry, owner.Token)
		}, probes: []probe{{host: "www.shop.test", method: http.MethodGet, path: "/", status: 200}}},
		{name: "refused/domain/stolen", refused: "tau domain claim shop.test", prepare: func(t *testing.T, work string) {
			dns.Set(boundTo(t, work)[:8]+".shop.test", owner.Token)
		}},
		{name: "with/domain/child", after: "with/domain/apex", probes: []probe{{host: "www.eu.shop.test", method: http.MethodGet, path: "/", status: 200}}},
		{name: "refused/domain/stolenchild", refused: "shop.test is proven to be another project's", prepare: func(t *testing.T, work string) {
			stolen := claim(t, work, "eu.shop.test")
			dns.Set(stolen.Entry, stolen.Token)
		}},
		{name: "with/certificate/provided", prepare: func(t *testing.T, work string) {
			c := claim(t, work, "given.test")
			dns.Set(c.Entry, c.Token)
		}, deployed: func(t *testing.T, work string) {
			answered(t, u.serving, boundTo(t, work), work, inClear)
			_, _, err := secured(t, u.serving, given)
			require.Error(t, err, "the name is served, and nothing is uploaded for it yet")
			until(t, "certificate upload", func() result {
				return tau("certificate", "upload", "www-given-test", "--chain", chainFile, "--key", keyFile, "--dir", work)
			})
		}, probes: []probe{given, inClear}},
		{name: "refused/certificate/widened", after: "with/certificate/provided", refused: "upload does not cover api.given.test"},
	} {
		t.Run(c.name, func(t *testing.T) { u.bothWays(t, c) })
	}
}
