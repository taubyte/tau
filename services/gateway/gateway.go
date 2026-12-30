// Package gateway is the way in: the only v2 service facing the internet, turning a
// request into a target.
//
//	a Host header      -> whose environment this is        [manifests]
//	that environment   -> what it currently runs           [manifests.Cache]
//	the name and path  -> which gateway resource serves it [the compiled config]
//	the route's handler-> a worker, over p2p
//
// Every policy (CORS, rate limits, methods, path matching, prefix stripping) comes
// from the config; an operator declares only the cloud's zone and node budgets. It
// chooses a route, never a node (Workers decides from live measurements).
//
// It binds no socket: Handler is served by the composer, which asks Certificate per
// name for TLS (tls.go). The transformer runs in shaped(), before anything sees the
// request, able to answer; a router runs in destination(), after it. Both run on a
// worker, where the project is warm.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"
	"github.com/libp2p/go-libp2p/core/network"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/objectcache"
	"github.com/taubyte/tau/pkg/ratelimit"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/utils/regex"
)

// Service is a gateway.
type Service struct {
	h       service.Host
	section hostConfig
	cfg     Config
	hosts   Hosts
	workers Workers
	buses   Buses
	admits  Admits

	projects *manifests.Cache[*specs.Project]
	limits   *ratelimit.Buckets
	// patterns is every route pattern this gateway has compiled.
	patterns regex.Cache
	now      func() time.Time

	// meter is where this service says what it accounted for. Nil is the
	// ordinary case; see meter.go.
	meter Meter

	// logger is where a failure the caller is not told about is said: the
	// service's own log, tau.gateway. relayLog is the same, for a port's proxy.
	logger   Logger
	relayLog *log.Logger

	// issuer orders a certificate. See tls.go.
	issuer Issuer

	// answers is what gateways that say `caching:` keep. See cache.go.
	answers *answers

	// cands memoises gatewayAt, a candKey's candidate: a compiled project never
	// changes once loaded. A request reads it without a lock; candMu orders the
	// writes and guards candProjects, the projects it holds, which bounds it.
	cands        sync.Map
	candMu       sync.Mutex
	candProjects map[*specs.Project]struct{}

	// owned is what Start opened for it, closed with it.
	owned     []io.Closer
	closeOnce sync.Once

	// handling is how many requests it is answering now, for placement.
	handling atomic.Int64
}

// candKey is a name within one compiled project.
type candKey struct {
	project *specs.Project
	name    string
}

// maxCandidateProjects bounds cands; past it the table starts over.
const maxCandidateProjects = 256

// New makes the gateway on its node from its section.
func New(h service.Host) (*Service, error) {
	var cfg hostConfig
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	cfg.Config.CloudFqdn = cfg.CloudFqdn
	s := &Service{h: h, section: cfg, now: h.Now, logger: logging.Logger("tau.gateway")}
	s.relayLog = log.New(warnings{s}, "", 0)
	return s, nil
}

// assemble validates its section and takes what the gateway reaches. It binds
// nothing: Handler is what a composer serves, and where it serves it is the
// composer's.
func (s *Service) assemble(cfg Config, p parts) error {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return err
	}

	var cacheOptions []objectcache.Option
	if cfg.MaxProjects != 0 {
		cacheOptions = append(cacheOptions, objectcache.WithMax(cfg.MaxProjects))
	}

	projects, err := manifests.NewCache(p.source, specs.Load, cacheOptions...)
	if err != nil {
		return err
	}

	s.cfg = cfg
	s.hosts, s.workers, s.buses, s.admits = p.hosts, p.workers, p.buses, p.admits
	s.projects = projects
	s.limits = ratelimit.NewBuckets(s.now, cfg.MaxHosts)
	s.issuer = p.issuer
	s.answers = newAnswers(cfg.CacheBudget)
	return nil
}

// Handler is what a composer serves.
func (s *Service) Handler() http.Handler { return s }

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handling.Add(1)
	defer s.handling.Add(-1)

	// A CA PROVING A NAME is answered before any name is looked up, since the
	// name may not be published yet on the node the CA reached, and only with
	// what cm says is open for the host and the token.
	if token, ok := strings.CutPrefix(r.URL.Path, acmeChallengePrefix); ok && s.issuer != nil && s.issuer.Ordering() {
		s.answerChallenge(w, r, token)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Timeout)
	defer cancel()

	if r.ContentLength != 0 {
		body := &sent{ReadCloser: r.Body}
		r.Body = body
		defer body.end(w)
	}

	// A deferred emission accounts every exit, including ones added later.
	x := &exchange{crossing: crossing{w: w, started: s.now()}}
	billed := &x.crossing
	w = billed
	defer func() { s.emit(ctx, billed.accounted(s.now())) }()

	name := hostOf(r)
	billed.host = name
	if name == "" {
		refuse(w, http.StatusBadRequest, "no host")
		return
	}

	projectName, environment, err := s.hosts.ResolveHost(ctx, name)
	if err == nil {
		billed.project, billed.environment = projectName, environment
	}
	if err != nil {
		if errors.Is(err, manifests.ErrNoHost) {
			refuse(w, http.StatusNotFound, "no site answers on "+name)
			return
		}
		refuse(w, statusFor(err), "the host table is unreachable")
		return
	}

	proj, release, err := s.projects.At(ctx, manifests.Deployment{Project: projectName, Environment: environment})
	if err != nil {
		refuse(w, statusFor(err), "this environment cannot be read")
		return
	}

	gw, ok := s.gatewayAt(proj, name)
	if !ok {
		// Manifests says this project owns the name and the compiled
		// project has nothing at it — a deploy that removed the gateway but
		// whose claim has not been released, or a name in a zone this node
		// cannot complete.
		refuse(w, http.StatusNotFound, "nothing serves "+name+" in this environment")
		return
	}

	m, found, methodOnly := pick(&s.patterns, gw, r.URL.Path, r.Method)
	if !found {
		// A preflight is answered from the name's policy even when the method
		// it asks about has no route, because that is a question about what is
		// allowed and not a request for a page.
		if r.Method == http.MethodOptions {
			cors(w, r, gw.gateway.Cors, name)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if methodOnly {
			refuse(w, http.StatusMethodNotAllowed, "that method is not served here")
			return
		}
		refuse(w, http.StatusNotFound, "no route matches "+r.URL.Path)
		return
	}

	cors(w, r, m.gateway.Cors, name)

	if why := s.cleartext(proj, r, name); why != "" {
		refuse(w, http.StatusMisdirectedRequest, why)
		return
	}

	if limit := m.gateway.RateLimit; limit.Rpm != nil && *limit.Rpm > 0 {
		rpm, burst := *limit.Rpm, int64(0)
		if limit.Burst != nil {
			burst = *limit.Burst
		}
		key := limitKey(limit.Key, r)
		if !s.limits.Allow(name+"\x00"+key, int(rpm), int(burst)) {
			w.Header().Set("Retry-After", retryAfter(int(rpm)))
			refuse(w, http.StatusTooManyRequests, "too many requests")
			return
		}
	}

	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if code, why := s.unbuilt(m); code != 0 {
		refuse(w, code, why)
		return
	}

	// A BODY THAT STREAMS is left on the connection, to be read as it is sent on.
	streamed := m.streams()
	var body []byte
	if !streamed {
		body, err = readBody(w, r, s.cfg.MaxBody)
		billed.in = int64(len(body))
		if err != nil {
			refuse(w, http.StatusRequestEntityTooLarge, "the request body is too large")
			return
		}
	}

	req := &x.req
	*req = invoke.Request{
		Method:  r.Method,
		Path:    r.URL.Path,
		Headers: r.Header,
		Body:    body,
	}

	// THE GUARD RUNS BEFORE THE TRANSFORMER, because a transformer shapes traffic
	// and a guard decides whether there is traffic to shape. Running it after would
	// hand somebody's filter a request the policy had not admitted, and would make
	// the refusal depend on what the transformer did to it first.
	if code, why := s.admitted(ctx, m, proj, projectName, environment, req); why != "" {
		refuse(w, code, why)
		return
	}

	// THE TRANSFORMER RUNS BEFORE THE REQUEST IS ROUTED, and may answer it.
	if answer, code, why := s.shaped(ctx, m, proj, projectName, environment, req); why != "" {
		refuse(w, code, why)
		return
	} else if answer != nil {
		// A TRANSFORMER ANSWERED, which is a served request: somebody's code ran
		// and produced this. A filter that rejects is doing its job, not
		// failing.
		billed.served = true
		writeTo(w, answer)
		return
	}

	// A request the transformer rewrote is routed as rewritten, among this gateway's
	// routes.
	if req.Path != r.URL.Path || req.Method != r.Method {
		var ok, methodOnly bool
		if m, ok, methodOnly = m.reroute(&s.patterns, req.Path, req.Method); !ok {
			if methodOnly {
				refuse(w, http.StatusMethodNotAllowed, "that method is not served here")
				return
			}
			refuse(w, http.StatusNotFound, "no route matches "+req.Path)
			return
		}
	}
	req.Path = m.stripped(req.Path)

	// A bus is attached here, after the transformer and before the router, so it gets
	// the route's path and methods, and the gateway's CORS, rate limit, guard and
	// transformer, like any handler.
	if m.handler().Kind == busKind {
		s.attachRouted(w, r, billed, m, proj, projectName, environment)
		return
	}

	// A KEPT ANSWER is served after the guard and the transformer, which decide per request,
	// and before anything that would ask the handler.
	key, cached := cacheKey(m, release.Object, name, r, req)
	if cached {
		if k, ok := s.answers.get(key, s.now()); ok {
			billed.served = true
			k.served(w, s.now())
			return
		}
	}

	// A package's files are read here rather than run: the same place in the order,
	// and nothing is invoked.
	if m.handler().Kind == packageKind {
		res, code, why := s.serveFiles(ctx, m, proj, projectName, environment, req)
		if why != "" {
			refuse(w, code, why)
			return
		}
		billed.served = true
		if cached {
			s.keep(w, key, routeTtl(m.gateway), res)
		}
		writeTo(w, res)
		return
	}

	// WHERE IT GOES, which is the route's own answer unless a function decides.
	// The router runs AFTER the transformer: one that saw the request first would be
	// deciding from a body somebody was about to redact.
	at, answer, code, why := s.destination(ctx, m, proj, projectName, environment, req)
	if why != "" {
		refuse(w, code, why)
		return
	}
	if answer != nil {
		billed.served = true
		writeTo(w, answer)
		return
	}

	// A PORT IS THE ROUTE'S, so it applies where the route's own handler is
	// the destination — a router that chose somewhere else chose a target and
	// not a socket on this one.
	var port string
	if router, _ := m.router(); router == "" {
		port = m.handler().Port
	}
	if port != "" {
		c := &relayed{s: s, w: w, billed: billed, at: at, port: port}
		if cached {
			c.keep, c.key, c.ttl = true, key, routeTtl(m.gateway)
		}
		c.serve(ctx, r, req, streamed)
		return
	}

	res, err := s.workers.Invoke(ctx, at, req)
	if err != nil {
		s.logger.Warnf("%s/%s %s/%s could not be served: %v", at.Project, at.Environment, at.Kind, at.Name, err)
		refuse(w, statusFor(err), whyNot(err, "this route could not be served"))
		return
	}

	// A WORKLOAD ANSWERED, which is what separates a served request from every
	// refusal this handler makes on its own — and the refusals are the half no
	// invocation count can show.
	billed.served = true

	if cached {
		s.keep(w, key, routeTtl(m.gateway), res)
	}
	writeTo(w, res)
}

// writeTo sends one invocation's answer, whoever produced it.
func writeTo(w http.ResponseWriter, res *invoke.Response) {
	// A response's values are its own and are handed over rather than copied a
	// value at a time, clipped so a later Add copies instead of writing past them.
	h := w.Header()
	for key, values := range res.Headers {
		if len(values) == 0 {
			continue
		}
		k := textproto.CanonicalMIMEHeaderKey(key)
		if held, ok := h[k]; ok {
			h[k] = append(held, values...)
		} else {
			h[k] = slices.Clip(values)
		}
	}
	status := res.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	w.Write(res.Body)
}

// admitted asks the gateway's guard whether this request may pass; an empty reason
// passes. A refusal says little: the guard's reason is for the operator.
func (s *Service) admitted(ctx context.Context, m match, p *specs.Project, projectName, environment string, req *invoke.Request) (int, string) {
	name, scope := m.guard()
	if name == "" {
		return 0, ""
	}

	admission, err := s.admits.AdmitRequest(ctx, worker.CalleeOf(p, specs.Address{
		Project:     projectName,
		Environment: environment,
		Scope:       scope,
		Kind:        specs.KindFunction,
		Name:        name,
	}), req)
	if err != nil {
		return http.StatusServiceUnavailable, whyNot(err, "the function that guards this name could not be run")
	}
	if admission.Denied != "" {
		return http.StatusForbidden, "this request was not admitted"
	}
	if len(admission.Granted) == 0 {
		// A GRANT OF NOTHING IS A DECIDED REFUSAL, and it is the commonest one
		// this world has — not an error, and not a pass.
		return http.StatusForbidden, "this request was not admitted"
	}
	return 0, ""
}

// destination is where this request goes: the route's declared handler, or
// whatever its router decided. A router that could not be run is not a 404: an
// unreadable routing table is this cloud's problem, not a missing path.
//
// It answers (address, nil, 0, "") to invoke, (_, answer, 0, "") to serve that
// response, and (_, nil, code, why) to refuse.
func (s *Service) destination(ctx context.Context, m match, p *specs.Project, projectName, environment string, req *invoke.Request) (worker.Callee, *invoke.Response, int, string) {
	router, scope := m.router()
	if router == "" {
		return worker.CalleeOf(p, m.address(projectName, environment)), nil, 0, ""
	}

	out, err := s.workers.Route(ctx, worker.CalleeOf(p, specs.Address{
		Project:     projectName,
		Environment: environment,
		Scope:       scope,
		Kind:        specs.KindFunction,
		Name:        router,
	}), req)
	if err != nil {
		s.logger.Warnf("%s/%s router %s could not be run: %v", projectName, environment, router, err)
		return worker.Callee{}, nil, http.StatusServiceUnavailable,
			whyNot(err, "the function that routes this name could not be run")
	}

	switch {
	case out.Answer != nil:
		return worker.Callee{}, out.Answer, 0, ""

	case out.None != "":
		// THE ROUTER RAN AND SAID NOTHING HANDLES THIS, which is the one case
		// where a 404 is the truth rather than a guess.
		return worker.Callee{}, nil, http.StatusNotFound, "nothing here handles that"

	case out.To != nil:
		at, name := m.at(out.To.Path())
		return worker.CalleeOf(p, specs.Address{
			Project:     projectName,
			Environment: environment,
			Scope:       at,
			Kind:        out.To.Kind,
			Name:        name,
		}), nil, 0, ""
	}

	return worker.Callee{}, nil, http.StatusBadGateway, "that router decided nothing"
}

// shaped runs the gateway's transformer over req, before it is routed. It may
// rewrite the request or answer it; when it cannot be run, the request fails.
//
// It answers (answer, 0, "") to answer with that response, (nil, 0, "") to carry
// on, and (nil, code, why) to refuse.
func (s *Service) shaped(ctx context.Context, m match, p *specs.Project, projectName, environment string, req *invoke.Request) (*invoke.Response, int, string) {
	t := m.gateway.Transformer
	if t == "" {
		return nil, 0, ""
	}
	scope, name := m.at(t)

	out, err := s.workers.Transform(ctx, worker.CalleeOf(p, specs.Address{
		Project:     projectName,
		Environment: environment,
		Scope:       scope,
		Kind:        specs.KindFunction,
		Name:        name,
	}), req)
	if err != nil {
		s.logger.Warnf("%s/%s transformer %s could not be run: %v", projectName, environment, t, err)
		return nil, http.StatusServiceUnavailable, whyNot(err, "the function every request to this name passes through could not be run")
	}

	switch {
	case out.Answer != nil:
		return out.Answer, 0, ""
	case out.Forward != nil:
		*req = *out.Forward
	}
	return nil, 0, ""
}

// unbuilt reports the parts of the vocabulary this gateway cannot yet honour,
// rather than serving a request as if they were not there.
func (s *Service) unbuilt(m match) (int, string) {
	return 0, ""
}

// gatewayAt is the gateway resource in this project answering on a name.
func (s *Service) gatewayAt(p *specs.Project, name string) (candidate, bool) {
	lookup := s.lookupName(name)

	k := candKey{project: p, name: lookup}
	if held, ok := s.cands.Load(k); ok {
		c := held.(candidate)
		return c, c.host.Kind == gatewayKind
	}

	out := readGateway(p, lookup)

	s.candMu.Lock()
	if _, ok := s.candProjects[p]; !ok {
		if s.candProjects == nil || len(s.candProjects) >= maxCandidateProjects {
			s.cands.Clear()
			s.candProjects = map[*specs.Project]struct{}{}
		}
		s.candProjects[p] = struct{}{}
	}
	s.cands.Store(k, out)
	s.candMu.Unlock()
	return out, out.host.Kind == gatewayKind
}

// readGateway is the gateway at lookup, zero when none is. Two zones may reach one
// gateway at the same name, and the compile refuses two gateways at one.
func readGateway(p *specs.Project, lookup string) candidate {
	for _, h := range p.At(lookup) {
		if h.Kind != gatewayKind {
			continue
		}
		r, _, err := p.Resource(h.Scope, h.Kind, h.Name)
		if err != nil {
			continue
		}
		return candidate{host: h, gateway: specs.ReadGateway(r)}
	}
	return candidate{}
}

// gatewayKind is an HTTP entry point. A proxy answers on a name too, but carries a
// raw connection, never a request.
const gatewayKind = specs.KindGateway

// exchange is one request's metering and, once it reaches a workload, what it hands
// one: a single allocation for both.
type exchange struct {
	crossing crossing
	req      invoke.Request
}

// readBody reads r's body whole, at most limit bytes. A request declaring none reads
// nothing, one declaring its length is read into exactly that, and one declaring
// more than limit is refused unread. Only a body of unknown length grows a buffer.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	switch {
	case r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0:
		return nil, nil
	case r.ContentLength > limit:
		return nil, &http.MaxBytesError{Limit: limit}
	case r.ContentLength > 0:
		body := make([]byte, r.ContentLength)
		n, err := io.ReadFull(http.MaxBytesReader(w, r.Body, limit), body)
		return body[:n], err
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
}

// hostOf is the name the request was made to, without its port and lowercased,
// since DNS is case-insensitive and a Host header carries what the client typed.
func hostOf(r *http.Request) string {
	name := r.Host
	if r.URL != nil && r.URL.Host != "" {
		name = r.URL.Host
	}
	if i := strings.LastIndex(name, ":"); i > 0 && !strings.Contains(name[i:], "]") {
		name = name[:i]
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
}

// statusFor turns a failure from below into what the client is told. A deployment
// missing a piece (tier, artifact, secret) is a 502: the caller can do nothing. A
// node at capacity, a port no worker could give a connection to, a service no node
// is known to run now, one that says it cannot answer now, and a call that got no
// answer at all are a 503, worth retrying. A 404 would send somebody looking for a
// typo.
func statusFor(err error) int {
	switch {
	case errors.Is(err, manifests.ErrNotPublished), errors.Is(err, specs.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout
	case missing(err):
		// Every worker can say another might run it, as one with no engine for it does.
		return http.StatusBadGateway
	case errors.Is(err, invoke.ErrAtCapacity), errors.Is(err, worker.ErrUnreachableNode), unanswered(err):
		return http.StatusServiceUnavailable
	case errors.Is(err, service.ErrNoneRuns), unplaced(err):
		// Nothing is placed to run it, or placement cannot be asked, now: a worker
		// placement names later, or a placement back in reach, may answer.
		return http.StatusServiceUnavailable
	}

	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return http.StatusNotFound
	case connect.CodeResourceExhausted, connect.CodeUnavailable:
		return http.StatusServiceUnavailable
	case connect.CodeDeadlineExceeded:
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// missing is a deployment a worker named a piece missing from: nothing here runs its
// kind, or its tier or what the platform built for it cannot be told.
func missing(err error) bool {
	return errors.Is(err, invoke.ErrNoRuntime) || errors.Is(err, worker.ErrNoRuntime) ||
		errors.Is(err, worker.ErrAmbiguous) || errors.Is(err, worker.ErrNoArtifact)
}

// unanswered is a call to another node that came back with nothing the node said:
// it never reached the node, its answer was lost on the way, or the stream a port is
// spoken over was reset under it. It says nothing about what was asked, and asking
// again may be answered.
func unanswered(err error) bool {
	var lost *connect.Error
	return rpc.Unreached(err) || errors.Is(err, network.ErrReset) ||
		(errors.As(err, &lost) && !connect.IsWireError(lost) &&
			(lost.Code() == connect.CodeUnavailable || lost.Code() == connect.CodeUnknown))
}

// refuse is the one place a failure body is written. It says nothing about the
// project: a public listener must not describe somebody's deployment.
// unplaced is a call no worker was asked to run: placement named none, or could not
// be asked.
func unplaced(err error) bool {
	return errors.Is(err, placements.ErrNonePlaced) || errors.Is(err, placements.ErrUnreachable) ||
		errors.Is(err, worker.ErrNoneNamed)
}

// whyNot is the reason a refusal gives for err: nothing placed to run it, and
// placement out of reach, are said as such, since neither is the workload's doing.
func whyNot(err error, why string) string {
	switch {
	case errors.Is(err, placements.ErrNonePlaced):
		return "no worker is placed to run this"
	case errors.Is(err, placements.ErrUnreachable):
		return "placement cannot be reached to say where this runs"
	}
	return why
}

func refuse(w http.ResponseWriter, status int, why string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintln(w, why)
}

// sent is a client's body, noting whether it was read to its end.
//
// AN ANSWER BEFORE THE END OF THE BODY ends it, the gateway's own refusals as much
// as a port's answer. net/http reads what is left of a body before it writes an
// answer the handler gave without reading it, so a client streaming its body would
// otherwise wait on its own refusal.
type sent struct {
	io.ReadCloser
	ended atomic.Bool
}

func (b *sent) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.ended.Store(true)
	}
	return n, err
}

// end stops reading the body where it is, once the answer is given.
func (b *sent) end(w http.ResponseWriter) {
	if !b.ended.Load() {
		http.NewResponseController(w).SetReadDeadline(longAgo)
	}
}

// Held is how many compiled projects are cached. It exists for a test and for an
// operator asking what a node is holding. Names are kept by the manifests reader the
// gateway resolves them through, not here.
func (s *Service) Held() int { return s.projects.Held() }
