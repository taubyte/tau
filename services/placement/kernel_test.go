package placement

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	placementv1 "github.com/taubyte/tau/pkg/proto/gen/tau/placement/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/services/cm/settings"
)

// kernel rechecks placement's promises from outside it. It reads the rows of
// placement's database as they are stored, the clock, the request a test made and
// the answer placement gave, and decides nothing placement decides: the store and
// the policy are the things checked, so the kernel shares none of their queries,
// keys or helpers.
//
//   - advice is the stored state's: every node that reported and holds the resource,
//     each socket of it, comes first, then nodes that reported and do not hold it, the
//     best of them, each part in one total order; up to n nodes, and always one to grow
//     onto when there is one; at one state, every placement node gives one answer;
//     and none for a resource the test did not deploy in the region; n and the load
//     are the region's, each its documented default where the region leaves it zero;
//   - carriers are within the bounds and the nodes advised, and pass the first only
//     while every node in use is past the load;
//   - a grant never leaves more nodes holding a resource than its ceiling, and a
//     refusal changes nothing;
//   - a report leaves its node holding what it reported, and what it was granted
//     within the policy's stale, and nothing else;
//   - a forgotten service leaves no row behind;
//   - after a sweep, no service has been silent longer than the policy keeps it; a
//     stale node is advised until the sweep forgets it, so the kernel checks
//     forgotten nodes only;
//   - an operation on one service of one node changes no row of another.
type kernel struct{ t testing.TB }

// The rows of placement's database, as the kernel reads them.
type (
	reportRow struct {
		peer, service string
		room          float64
		handling      int64
		addresses     string
	}
	placementRow struct {
		service, resource, peer, protocol, transport string
		port                                         int
	}
	seenRow struct {
		peer, service string
		at            int64
	}
	grantRow struct {
		service, resource, peer string
		at                      int64
	}
)

func (r *reportRow) fields() []any {
	return []any{&r.peer, &r.service, &r.room, &r.handling, &r.addresses}
}

func (r *placementRow) fields() []any {
	return []any{&r.service, &r.resource, &r.peer, &r.protocol, &r.transport, &r.port}
}

func (r *seenRow) fields() []any  { return []any{&r.peer, &r.service, &r.at} }
func (r *grantRow) fields() []any { return []any{&r.service, &r.resource, &r.peer, &r.at} }

// state is every row of placement's database.
type state struct {
	reports    []reportRow
	placements []placementRow
	seen       []seenRow
	granted    []grantRow
}

func (s state) equal(o state) bool {
	return slices.Equal(s.reports, o.reports) && slices.Equal(s.placements, o.placements) &&
		slices.Equal(s.seen, o.seen) && slices.Equal(s.granted, o.granted)
}

// scanned is a row type read through its fields.
type scanned[R any] interface {
	*R
	fields() []any
}

func rowsOf[R any, P scanned[R]](ctx context.Context, db *raftsql.Database, made map[string]bool, table, columns string) ([]R, error) {
	if !made[table] {
		return nil, nil
	}
	rows, err := db.Reads().Query(ctx, `SELECT `+columns+` FROM `+table+` ORDER BY `+columns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []R
	var r R
	for rows.Next(P(&r).fields()...) {
		out = append(out, r)
	}
	return out, rows.Err()
}

// read is every row of placement's database; a table not made yet holds none.
func read(ctx context.Context, db *raftsql.Database) (state, error) {
	var st state
	rows, err := db.Reads().Query(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return st, err
	}
	made := map[string]bool{}
	var name string
	for rows.Next(&name) {
		made[name] = true
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	if st.reports, err = rowsOf[reportRow](ctx, db, made, "reports", "peer, service, room, handling, addresses"); err != nil {
		return st, err
	}
	if st.placements, err = rowsOf[placementRow](ctx, db, made, "placements", "service, resource, peer, protocol, transport, port"); err != nil {
		return st, err
	}
	if st.seen, err = rowsOf[seenRow](ctx, db, made, "seen", "peer, service, at"); err != nil {
		return st, err
	}
	st.granted, err = rowsOf[grantRow](ctx, db, made, "granted", "service, resource, peer, at")
	return st, err
}

// whose is the rows one operation is about: a service's on a node, or one resource's
// of it when resource is set.
type whose struct{ peer, service, resource string }

func (w whose) String() string {
	if w.resource == "" {
		return w.service + " on " + w.peer
	}
	return w.service + "'s " + w.resource + " on " + w.peer
}

func (r reportRow) of(w whose) bool {
	return w.resource == "" && r.peer == w.peer && r.service == w.service
}

func (r placementRow) of(w whose) bool {
	return r.peer == w.peer && r.service == w.service && (w.resource == "" || r.resource == w.resource)
}

func (r seenRow) of(w whose) bool {
	return w.resource == "" && r.peer == w.peer && r.service == w.service
}

func (r grantRow) of(w whose) bool {
	return r.peer == w.peer && r.service == w.service && (w.resource == "" || r.resource == w.resource)
}

type row interface {
	comparable
	of(whose) bool
}

func mine[R row](rows []R, w whose) []R {
	return slices.DeleteFunc(slices.Clone(rows), func(r R) bool { return !r.of(w) })
}

func others[R row](rows []R, w whose) []R {
	return slices.DeleteFunc(slices.Clone(rows), func(r R) bool { return r.of(w) })
}

func untouched[R row](k *kernel, op string, w whose, table string, before, after []R) {
	if !slices.Equal(others(before, w), others(after, w)) {
		k.t.Fatalf("kernel: %s of %s changed %s rows of others", op, w, table)
	}
}

// untouched is an operation about w that changed no row of anyone else.
func (k *kernel) untouched(op string, w whose, before, after state) {
	untouched(k, op, w, "reports", before.reports, after.reports)
	untouched(k, op, w, "placements", before.placements, after.placements)
	untouched(k, op, w, "seen", before.seen, after.seen)
	untouched(k, op, w, "granted", before.granted, after.granted)
}

// sighted is a candidate as the kernel compares it: as its rows store it.
type sighted struct {
	peer                                     string
	holds                                    bool
	room                                     float64
	handling                                 int64
	addresses, resource, protocol, transport string
	port                                     int
}

func sightedOf(c candidate) sighted {
	return sighted{
		peer: c.peer, holds: c.holds, room: c.room, handling: int64(c.handling), addresses: strings.Join(c.addresses, "\n"),
		resource: c.resource, protocol: c.protocol, transport: c.transport, port: c.port,
	}
}

func sightsOf(cs []candidate) []sighted {
	out := make([]sighted, len(cs))
	for i, c := range cs {
		out[i] = sightedOf(c)
	}
	return out
}

// sightsIn is the candidates of an answer to advising resource: a holder's socket is
// one of the resource asked.
func sightsIn(resource string, cs []*placementv1.Candidate) []sighted {
	out := make([]sighted, len(cs))
	for i, c := range cs {
		out[i] = sighted{
			peer: c.GetPeer(), holds: c.GetHolds(), room: c.GetRoom(), handling: int64(c.GetHandling()),
			addresses: strings.Join(c.GetAddresses(), "\n"), protocol: c.GetProtocol(), transport: c.GetTransport(), port: int(c.GetPort()),
		}
		if c.GetHolds() {
			out[i].resource = resource
		}
	}
	return out
}

// ranked orders candidates by room, most first, then by what they are handling,
// least first, then by node and socket, so that no two are ever equal.
func ranked(a, b sighted) int {
	return cmp.Or(cmp.Compare(b.room, a.room), cmp.Compare(a.handling, b.handling),
		cmp.Compare(a.peer, b.peer), cmp.Compare(a.protocol, b.protocol), cmp.Compare(a.transport, b.transport))
}

func (k *kernel) inOrder(what string, part []sighted) bool {
	for i := 1; i < len(part); i++ {
		if ranked(part[i-1], part[i]) >= 0 {
			k.t.Fatalf("kernel: advice on %s names %s before %s, out of order", what, part[i-1].peer, part[i].peer)
			return false
		}
	}
	return true
}

// advice is got, the answer to advising service's resource up to n nodes, against st.
func (k *kernel) advice(st state, service, resource string, n int, seen []sighted) {
	what := service + "'s " + resource
	reported := map[string]reportRow{}
	for _, r := range st.reports {
		if r.service == service {
			reported[r.peer] = r
		}
	}
	var holders []sighted
	holding := map[string]bool{}
	for _, p := range st.placements {
		r, ok := reported[p.peer]
		if p.service != service || p.resource != resource || !ok {
			continue
		}
		holders = append(holders, sighted{
			peer: p.peer, holds: true, room: r.room, handling: r.handling, addresses: r.addresses,
			resource: resource, protocol: p.protocol, transport: p.transport, port: p.port,
		})
		holding[p.peer] = true
	}
	var free []sighted
	for _, r := range st.reports {
		if r.service == service && !holding[r.peer] {
			free = append(free, sighted{peer: r.peer, room: r.room, handling: r.handling, addresses: r.addresses})
		}
	}
	slices.SortFunc(holders, ranked)
	slices.SortFunc(free, ranked)

	first := 0
	for first < len(seen) && seen[first].holds {
		first++
	}
	held, rest := seen[:first], seen[first:]
	for _, s := range rest {
		if s.holds {
			k.t.Fatalf("kernel: advice on %s names %s, holding it, after a node that does not", what, s.peer)
			return
		}
	}
	if !k.inOrder(what, held) || !k.inOrder(what, rest) {
		return
	}
	if !slices.Equal(held, holders) {
		k.t.Fatalf("kernel: advice on %s names holders %v where the database holds %v", what, held, holders)
		return
	}
	for i, s := range rest {
		j := slices.IndexFunc(free, func(f sighted) bool { return f.peer == s.peer })
		switch {
		case j < 0:
			k.t.Fatalf("kernel: advice on %s names %s, no node that reported and does not hold it", what, s.peer)
			return
		case free[j] != s:
			k.t.Fatalf("kernel: advice on %s names %v where %s reported %v", what, s, s.peer, free[j])
			return
		case j != i:
			k.t.Fatalf("kernel: advice on %s names %s and passes over %s, ranked before it", what, s.peer, free[i].peer)
			return
		}
	}
	nodes := len(holding) + len(rest)
	switch {
	case len(free) > 0 && len(rest) == 0:
		k.t.Fatalf("kernel: advice on %s names no node to grow onto, while %s does not hold it", what, free[0].peer)
	case len(rest) < len(free) && nodes < n:
		k.t.Fatalf("kernel: advice on %s names %d nodes of the %d asked, leaving out %s", what, nodes, n, free[len(rest)].peer)
	case len(rest) > 0 && nodes > max(n, len(holding)+1):
		k.t.Fatalf("kernel: advice on %s names %d nodes, past the %d asked", what, nodes, max(n, len(holding)+1))
	}
}

// carriers is got, how many of cs to use now within b, against a node's load: no
// more than the ceiling and the nodes, no fewer than the floor, and past the first
// only while every node in use is past the load. With no load, every holder is
// past it.
func (k *kernel) carriers(cs []sighted, b bounds, load int, got int) {
	var nodes []sighted
	for _, c := range cs {
		if !slices.ContainsFunc(nodes, func(o sighted) bool { return o.peer == c.peer }) {
			nodes = append(nodes, c)
		}
	}
	ceiling := len(nodes)
	if b.most > 0 {
		ceiling = min(ceiling, b.most)
	}
	floor := min(max(b.least, 1), ceiling)
	busy := 0
	for busy < len(nodes) && nodes[busy].holds && (load <= 0 || nodes[busy].handling >= int64(load)) {
		busy++
	}
	switch {
	case got > ceiling:
		k.t.Fatalf("kernel: %d carriers of %d nodes, at most %d", got, len(nodes), b.most)
	case got < floor:
		k.t.Fatalf("kernel: %d carriers, under the floor of %d", got, floor)
	case got > floor && busy < got-1:
		k.t.Fatalf("kernel: %d carriers while %s, in use, is not past the load", got, nodes[busy].peer)
	case got < ceiling && busy >= got:
		k.t.Fatalf("kernel: %d carriers while every one in use is past the load and %d nodes could carry it", got, ceiling)
	}
}

// within is a resource held by no more nodes than its ceiling.
func (k *kernel) within(st state, service, resource string, most int) {
	nodes := map[string]bool{}
	for _, p := range st.placements {
		if p.service == service && p.resource == resource {
			nodes[p.peer] = true
		}
	}
	if len(nodes) > most {
		k.t.Fatalf("kernel: %d nodes hold %s's %s, past its most of %d", len(nodes), service, resource, most)
	}
}

// granted is a grant of service's resource to peer, up to most nodes, answered ok at
// now.
func (k *kernel) granted(before, after state, peer, service, resource string, most int, ok bool, now time.Time) {
	w := whose{peer: peer, service: service, resource: resource}
	k.untouched("a grant", w, before, after)
	if !ok {
		if !before.equal(after) {
			k.t.Fatalf("kernel: a refused grant of %s changed the database", w)
		}
		elsewhere := map[string]bool{}
		for _, p := range before.placements {
			if p.service == service && p.resource == resource && p.peer != peer {
				elsewhere[p.peer] = true
			}
		}
		if len(elsewhere) < most {
			k.t.Fatalf("kernel: a grant of %s was refused with %d other nodes holding it, under its most of %d", w, len(elsewhere), most)
		}
		return
	}
	k.within(after, service, resource, most)
	if len(mine(after.placements, w)) == 0 {
		k.t.Fatalf("kernel: a grant of %s does not leave it held", w)
	}
	if g := mine(after.granted, w); len(g) != 1 || g[0].at != now.UnixNano() {
		k.t.Fatalf("kernel: a grant of %s is not recorded as made at %v: %v", w, now, g)
	}
}

// kept is r, a report kept at now under a policy whose reports go stale after stale.
func (k *kernel) kept(before, after state, r report, stale time.Duration, now time.Time) {
	w := whose{peer: r.peer, service: r.service}
	k.untouched("a report", w, before, after)
	cutoff := now.Add(-stale).UnixNano()
	fresh := map[string]bool{}
	for _, g := range mine(before.granted, w) {
		if g.at > cutoff {
			fresh[g.resource] = true
		}
	}
	held := mine(after.placements, w)
	for _, p := range r.placements {
		if !slices.ContainsFunc(held, func(h placementRow) bool {
			return h.resource == p.resource && h.protocol == p.protocol && h.transport == p.transport && h.port == p.port
		}) {
			k.t.Fatalf("kernel: a report of %s leaves %v not held as reported", w, p)
		}
	}
	reported := func(h placementRow) bool {
		return slices.ContainsFunc(r.placements, func(p placed) bool {
			return h.resource == p.resource && h.protocol == p.protocol && h.transport == p.transport
		})
	}
	for _, h := range held {
		switch {
		case reported(h):
		case !fresh[h.resource]:
			k.t.Fatalf("kernel: a report of %s keeps %s, neither reported nor granted within the stale", w, h.resource)
		case !slices.Contains(before.placements, h):
			k.t.Fatalf("kernel: a report of %s holds %s it did not report", w, h.resource)
		}
	}
	for _, h := range mine(before.placements, w) {
		if !reported(h) && fresh[h.resource] && !slices.Contains(held, h) {
			k.t.Fatalf("kernel: a report of %s drops %s, granted within the stale", w, h.resource)
		}
	}

	rows := mine(after.reports, w)
	if len(rows) != 1 {
		k.t.Fatalf("kernel: a report of %s leaves %d reports of it", w, len(rows))
		return
	}
	got := rows[0]
	if got.handling != int64(r.handling) || got.addresses != strings.Join(r.addresses, "\n") {
		k.t.Fatalf("kernel: a report of %s is stored as %v", w, got)
	}
	if was := mine(before.reports, w); got.room != r.room && (len(was) == 0 || got.room != was[0].room) {
		k.t.Fatalf("kernel: a report of %s with room %v stores room %v, neither it nor the room before", w, r.room, got.room)
	}
	if s := mine(after.seen, w); len(s) != 1 || s[0].at != now.UnixNano() {
		k.t.Fatalf("kernel: a report of %s does not mark it heard at %v: %v", w, now, s)
	}
	for _, g := range mine(after.granted, w) {
		if g.at <= cutoff || !slices.Contains(before.granted, g) {
			k.t.Fatalf("kernel: a report of %s leaves a grant of %s past the stale, or one it made", w, g.resource)
		}
	}
	for _, g := range mine(before.granted, w) {
		if g.at > cutoff && !slices.Contains(after.granted, g) {
			k.t.Fatalf("kernel: a report of %s drops its grant of %s within the stale", w, g.resource)
		}
	}
}

// heard is peer's service marked heard at now, which changes nothing else.
func (k *kernel) heard(before, after state, peer, service string, now time.Time) {
	w := whose{peer: peer, service: service}
	want := before
	want.seen = slices.Clone(before.seen)
	for i, s := range want.seen {
		if s.of(w) {
			want.seen[i].at = now.UnixNano()
		}
	}
	if !want.equal(after) {
		k.t.Fatalf("kernel: hearing from %s changed more than when it was heard", w)
	}
}

// forgot is peer's service forgotten.
func (k *kernel) forgot(before, after state, peer, service string) {
	w := whose{peer: peer, service: service}
	k.untouched("forgetting", w, before, after)
	if left := len(mine(after.reports, w)) + len(mine(after.placements, w)) + len(mine(after.seen, w)) + len(mine(after.granted, w)); left > 0 {
		k.t.Fatalf("kernel: forgetting %s left %d rows of it", w, left)
	}
}

// swept is the database after a sweep begun at at, under a policy that forgets a
// service silent for gone.
func (k *kernel) swept(after state, at time.Time, gone time.Duration) {
	for _, s := range after.seen {
		if s.at <= at.Add(-gone).UnixNano() {
			k.t.Fatalf("kernel: after a sweep at %v, %s on %s is kept, silent since %v", at, s.service, s.peer, time.Unix(0, s.at))
		}
	}
}

// view is one placement node's advice on everything its database holds, and the
// state it was read at.
type view struct {
	node   string
	at     state
	advice []answered
}

// answered is one resource asked of a service, whether the test deployed it here and
// within what bounds, and the answer.
type answered struct {
	service, resource string
	here              bool
	within            bounds
	candidates        []sighted
	carriers          int
}

// agree is each view's advice rechecked against the state it was read at, for the
// region's candidates, or a resource's floor when that is more, under load, and
// empty for a resource not deployed here; and every two views read at one state
// giving one answer.
func (k *kernel) agree(views []view, candidates, load int) {
	for _, v := range views {
		w := views[0]
		if !v.at.equal(w.at) || len(v.advice) != len(w.advice) {
			continue
		}
		for i, a := range v.advice {
			b := w.advice[i]
			if a.service != b.service || a.resource != b.resource {
				continue
			}
			if a.carriers != b.carriers || !slices.Equal(a.candidates, b.candidates) {
				k.t.Fatalf("kernel: at one state, %s and %s advise %s's %s differently: %v of %v and %v of %v",
					w.node, v.node, a.service, a.resource, b.carriers, b.candidates, a.carriers, a.candidates)
			}
		}
	}
	for _, v := range views {
		for _, a := range v.advice {
			if !a.here {
				if len(a.candidates) > 0 || a.carriers > 0 {
					k.t.Fatalf("kernel: %s advises %s's %s, not deployed here, as %d carriers of %v",
						v.node, a.service, a.resource, a.carriers, a.candidates)
				}
				continue
			}
			k.advice(v.at, a.service, a.resource, max(candidates, a.within.least), a.candidates)
			k.carriers(a.candidates, a.within, load, a.carriers)
		}
	}
}

// nobody is a resource no test places.
const nobody = "a resource nobody holds"

// asked is what the kernel asks of a state: for every service it knows, each
// resource held by it and one held by nobody, as the test deployed it.
func asked(st state, deployments map[string]*deployment) []answered {
	services := map[string][]string{}
	for _, r := range st.reports {
		services[r.service] = nil
	}
	for _, p := range st.placements {
		if !slices.Contains(services[p.service], p.resource) {
			services[p.service] = append(services[p.service], p.resource)
		}
	}
	var out []answered
	for _, service := range slices.Sorted(maps.Keys(services)) {
		for _, resource := range append(slices.Sorted(slices.Values(services[service])), nobody) {
			here, b := deployedHere(resource, deployments)
			out = append(out, answered{service: service, resource: resource, here: here, within: b})
		}
	}
	return out
}

// deployedHere is whether the test deployed resource in the region, and within what
// bounds, by the kernel's own reading of a handle: project/environment is a
// deployment, and project/environment/id one of its resources, deployed while the
// deployment is and the test placed it. Anything else is no project's, deployed
// wherever it is held, on at least one node and with no ceiling.
func deployedHere(resource string, deployments map[string]*deployment) (bool, bounds) {
	project, rest, _ := strings.Cut(resource, "/")
	environment, id, _ := strings.Cut(rest, "/")
	if project == "" || environment == "" {
		return true, bounds{least: 1}
	}
	d, ok := deployments[project+"/"+environment]
	switch {
	case !ok || !d.here:
		return false, bounds{}
	case id == "":
		return true, bounds{least: 1}
	}
	b, ok := d.resources[id]
	return ok, b
}

// recheck is the kernel over every placement node still open once a test is done:
// read at one state, each node's advice on everything it holds is that state's, and
// every node gives the same.
func (c *cloud) recheck() {
	k := &kernel{t: c.t}
	candidates, load := regionsPolicy(c.region)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		views, err := c.views(ctx, k)
		if err == nil {
			k.agree(views, candidates, load)
			return
		}
		if ctx.Err() != nil {
			c.t.Fatalf("kernel: placement's nodes never held one state to be asked at: %v", err)
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// regionsPolicy is how many candidates a region's placement names and the load past
// which a node is busy, as cm's settings document them: a field left zero is its
// default, three candidates and a thousand things handled.
func regionsPolicy(r settings.Region) (candidates, load int) {
	candidates, load = r.PlacementCandidates, r.PlacementLoad
	if candidates <= 0 {
		candidates = 3
	}
	if load <= 0 {
		load = 1000
	}
	return candidates, load
}

var errMoved = errors.New("the state moved while it was asked")

// views is every open placement node's answers to Advise, or why they are not
// settled: every node read at one state that did not move while it was asked. A node
// whose database cannot be read, or that cannot answer, is not settled.
func (c *cloud) views(ctx context.Context, k *kernel) ([]view, error) {
	var out []view
	for _, p := range c.places {
		if p.closing() != nil {
			continue
		}
		before, err := read(ctx, p.db)
		if err != nil {
			return nil, err
		}
		v := view{node: p.host.ID().String(), at: before}
		for _, a := range asked(before, c.deployments) {
			res, err := handler{srv: p}.Advise(ctx, connect.NewRequest(&placementv1.AdviseRequest{Service: a.service, Resources: []string{a.resource}}))
			if err != nil {
				return nil, err
			}
			got := res.Msg.GetAdvice()
			if len(got) != 1 || got[0].GetResource() != a.resource {
				k.t.Fatalf("kernel: %s asked to advise %s's %s answers %v", v.node, a.service, a.resource, got)
				return nil, errMoved
			}
			a.candidates, a.carriers = sightsIn(a.resource, got[0].GetCandidates()), int(got[0].GetCarriers())
			v.advice = append(v.advice, a)
		}
		after, err := read(ctx, p.db)
		switch {
		case err != nil:
			return nil, err
		case !after.equal(before), len(out) > 0 && !out[0].at.equal(before):
			return nil, errMoved
		}
		out = append(out, v)
	}
	return out, nil
}

// checked is the store with the kernel rechecking each operation a test makes on it,
// against the rows before and after it and the test's clock.
type checked struct {
	*store
	k     *kernel
	clock *testClock
}

// before is the database before an operation, and whether it could be read: one that
// cannot is the operation's to fail on.
func (c *checked) before(ctx context.Context) (state, bool) {
	st, err := read(ctx, c.db)
	return st, err == nil
}

func (c *checked) after(ctx context.Context, unread bool) (state, bool) {
	st, err := read(ctx, c.db)
	switch {
	case unread:
		c.k.t.Fatalf("kernel: an operation succeeded on a database that could not be read before it")
	case err != nil:
		c.k.t.Fatalf("kernel: reading the database after an operation: %v", err)
	}
	return st, !unread && err == nil
}

func (c *checked) keep(ctx context.Context, r report, pol policy) error {
	before, ok := c.before(ctx)
	if err := c.store.keep(ctx, r, pol); err != nil {
		return err
	}
	if after, ok := c.after(ctx, !ok); ok {
		c.k.kept(before, after, r, pol.stale, c.clock.now())
	}
	return nil
}

func (c *checked) seen(ctx context.Context, peer, service string) error {
	before, ok := c.before(ctx)
	if err := c.store.seen(ctx, peer, service); err != nil {
		return err
	}
	if after, ok := c.after(ctx, !ok); ok {
		c.k.heard(before, after, peer, service, c.clock.now())
	}
	return nil
}

func (c *checked) forget(ctx context.Context, peer, service string) error {
	before, ok := c.before(ctx)
	if err := c.store.forget(ctx, peer, service); err != nil {
		return err
	}
	if after, ok := c.after(ctx, !ok); ok {
		c.k.forgot(before, after, peer, service)
	}
	return nil
}

func (c *checked) grant(ctx context.Context, peer, service, resource string, most int) (bool, error) {
	before, ok := c.before(ctx)
	granted, err := c.store.grant(ctx, peer, service, resource, most)
	if err != nil {
		return granted, err
	}
	if after, ok := c.after(ctx, !ok); ok {
		c.k.granted(before, after, peer, service, resource, most, granted, c.clock.now())
	}
	return granted, nil
}

func (c *checked) advise(ctx context.Context, service, resource string, n int, d *protocolcache.Depends) ([]candidate, error) {
	before, ok := c.before(ctx)
	cs, err := c.store.advise(ctx, service, resource, n, d)
	if err != nil {
		return cs, err
	}
	if after, ok := c.after(ctx, !ok); ok {
		if !after.equal(before) {
			c.k.t.Fatalf("kernel: advice on %s's %s changed the database", service, resource)
		}
		c.k.advice(before, service, resource, n, sightsOf(cs))
	}
	return cs, nil
}

// refusal is a testing.TB that keeps the first thing the kernel refused rather than
// failing on it.
type refusal struct {
	testing.TB
	said string
}

func (r *refusal) Fatalf(format string, args ...any) {
	if r.said == "" {
		r.said = fmt.Sprintf(format, args...)
	}
}

// take is what the kernel refused since the last take.
func (r *refusal) take() string {
	said := r.said
	r.said = ""
	return said
}

func underKernel(t *testing.T) (*kernel, *refusal) {
	r := &refusal{TB: t}
	return &kernel{t: r}, r
}

// The kernel's rules, each shown a placement that broke it: an answer or a database
// as a bug would leave it.

// a and b hold worker's r, c and e hold nothing.
func held() state {
	return state{
		reports: []reportRow{
			{peer: "a", service: "worker", room: 0.9, handling: 1},
			{peer: "b", service: "worker", room: 0.5, handling: 2},
			{peer: "c", service: "worker", room: 0.7},
			{peer: "e", service: "worker", room: 0.6},
		},
		placements: []placementRow{{service: "worker", resource: "r", peer: "a"}, {service: "worker", resource: "r", peer: "b"}},
	}
}

var (
	holdsA = sighted{peer: "a", holds: true, room: 0.9, handling: 1, resource: "r"}
	holdsB = sighted{peer: "b", holds: true, room: 0.5, handling: 2, resource: "r"}
	freeC  = sighted{peer: "c", room: 0.7}
	freeE  = sighted{peer: "e", room: 0.6}
)

func TestTheKernelRefusesAdviceThatIsNotTheStates(t *testing.T) {
	k, r := underKernel(t)
	st := held()
	k.advice(st, "worker", "r", 3, []sighted{holdsA, holdsB, freeC})
	require.Empty(t, r.take())
	k.advice(st, "worker", "r", 4, []sighted{holdsA, holdsB, freeC, freeE})
	require.Empty(t, r.take())

	k.advice(st, "worker", "r", 3, []sighted{holdsB, holdsA, freeC})
	require.Contains(t, r.take(), "out of order")
	k.advice(st, "worker", "r", 3, []sighted{holdsA, freeC, holdsB})
	require.Contains(t, r.take(), "after a node that does not")
	k.advice(st, "worker", "r", 3, []sighted{holdsA, freeC})
	require.Contains(t, r.take(), "names holders")
	k.advice(st, "worker", "r", 3, []sighted{holdsA, holdsB, {peer: "d", room: 0.8}})
	require.Contains(t, r.take(), "d, no node that reported")
	k.advice(st, "worker", "r", 3, []sighted{holdsA, holdsB, {peer: "c", room: 0.7, handling: 9}})
	require.Contains(t, r.take(), "where c reported")
	k.advice(st, "worker", "r", 3, []sighted{holdsA, holdsB, freeE})
	require.Contains(t, r.take(), "passes over c")
	k.advice(st, "worker", "r", 2, []sighted{holdsA, holdsB})
	require.Contains(t, r.take(), "no node to grow onto")
	k.advice(st, "worker", "r", 4, []sighted{holdsA, holdsB, freeC})
	require.Contains(t, r.take(), "leaving out e")
	k.advice(st, "worker", "r", 2, []sighted{holdsA, holdsB, freeC, freeE})
	require.Contains(t, r.take(), "past the 3 asked")
}

func TestTheKernelRefusesCarriersOutsideTheLoadAndTheBounds(t *testing.T) {
	k, r := underKernel(t)
	busy := []sighted{{peer: "a", holds: true, handling: 100}, {peer: "b"}, {peer: "c"}}
	idle := []sighted{{peer: "a", holds: true, handling: 1}, {peer: "b"}, {peer: "c"}}
	k.carriers(busy, unbounded, 100, 2)
	k.carriers(idle, unbounded, 100, 1)
	k.carriers(idle, bounds{least: 3}, 100, 3)
	require.Empty(t, r.take())

	k.carriers(busy, bounds{least: 1, most: 1}, 100, 2)
	require.Contains(t, r.take(), "at most 1")
	k.carriers(idle, bounds{least: 2}, 100, 1)
	require.Contains(t, r.take(), "under the floor")
	k.carriers(idle, unbounded, 100, 2)
	require.Contains(t, r.take(), "a, in use, is not past the load")
	k.carriers(busy, unbounded, 100, 1)
	require.Contains(t, r.take(), "every one in use is past the load")
	k.carriers(idle, unbounded, 0, 1)
	require.Contains(t, r.take(), "every one in use is past the load", "with no load, every holder is past it")
}

func TestTheKernelRefusesAGrantPastTheCeilingOrARefusalUnderIt(t *testing.T) {
	k, r := underKernel(t)
	now := time.Unix(100, 0)
	before := held()
	after := held()
	after.placements = append(after.placements, placementRow{service: "worker", resource: "r", peer: "c"})
	after.granted = []grantRow{{service: "worker", resource: "r", peer: "c", at: now.UnixNano()}}
	k.granted(before, after, "c", "worker", "r", 3, true, now)
	require.Empty(t, r.take())
	k.granted(before, before, "c", "worker", "r", 2, false, now)
	require.Empty(t, r.take())

	k.granted(before, after, "c", "worker", "r", 2, true, now)
	require.Contains(t, r.take(), "past its most of 2")
	k.granted(before, before, "c", "worker", "r", 3, false, now)
	require.Contains(t, r.take(), "under its most of 3")
	k.granted(before, after, "c", "worker", "r", 2, false, now)
	require.Contains(t, r.take(), "a refused grant")
	k.granted(before, before, "c", "worker", "r", 3, true, now)
	require.Contains(t, r.take(), "does not leave it held")
	stolen := held()
	stolen.placements = []placementRow{{service: "worker", resource: "r", peer: "c"}}
	stolen.granted = after.granted
	k.granted(before, stolen, "c", "worker", "r", 3, true, now)
	require.Contains(t, r.take(), "changed placements rows of others")
}

func TestTheKernelRefusesAReportNotKeptAsReported(t *testing.T) {
	k, r := underKernel(t)
	now := time.Unix(1000, 0)
	before := held()
	before.placements = append(before.placements,
		placementRow{service: "worker", resource: "old", peer: "c"}, placementRow{service: "worker", resource: "granted", peer: "c"})
	before.granted = []grantRow{{service: "worker", resource: "granted", peer: "c", at: now.Add(-time.Second).UnixNano()}}
	rep := report{peer: "c", service: "worker", room: 0.7, placements: []placed{{resource: "new", protocol: "https", transport: "tcp", port: 4}}}
	good := func() state {
		after := held()
		after.placements = append(after.placements,
			placementRow{service: "worker", resource: "granted", peer: "c"}, placementRow{service: "worker", resource: "new", peer: "c", protocol: "https", transport: "tcp", port: 4})
		after.seen = []seenRow{{peer: "c", service: "worker", at: now.UnixNano()}}
		after.granted = before.granted
		return after
	}
	k.kept(before, good(), rep, time.Minute, now)
	require.Empty(t, r.take())

	after := good()
	after.placements[3].port = 5
	k.kept(before, after, rep, time.Minute, now)
	require.Contains(t, r.take(), "not held as reported")
	after = good()
	after.placements = append(after.placements, placementRow{service: "worker", resource: "old", peer: "c"})
	k.kept(before, after, rep, time.Minute, now)
	require.Contains(t, r.take(), "keeps old, neither reported nor granted")
	after = good()
	after.placements = slices.Delete(after.placements, 2, 3)
	k.kept(before, after, rep, time.Minute, now)
	require.Contains(t, r.take(), "drops granted")
	after = good()
	after.granted = nil
	k.kept(before, after, rep, time.Minute, now)
	require.Contains(t, r.take(), "drops its grant of granted")
	after = good()
	after.placements = slices.Delete(after.placements, 2, 3)
	k.kept(before, after, rep, time.Millisecond, now)
	require.Contains(t, r.take(), "leaves a grant of granted past the stale")
	after = good()
	after.placements = slices.Delete(after.placements, 1, 2)
	k.kept(before, after, rep, time.Minute, now)
	require.Contains(t, r.take(), "changed placements rows of others")
	after = good()
	after.seen[0].at--
	k.kept(before, after, rep, time.Minute, now)
	require.Contains(t, r.take(), "does not mark it heard")
	after = good()
	after.reports[2].room = 0.1
	k.kept(before, after, rep, time.Minute, now)
	require.Contains(t, r.take(), "neither it nor the room before")
}

func TestTheKernelRefusesWhatForgettingOrHearingLeaves(t *testing.T) {
	k, r := underKernel(t)
	now := time.Unix(1000, 0)
	before := held()
	before.seen = []seenRow{{peer: "a", service: "worker", at: 1}, {peer: "b", service: "worker", at: 1}}
	before.granted = []grantRow{{service: "worker", resource: "r", peer: "a", at: 1}}
	after := state{reports: before.reports[1:], placements: before.placements[1:], seen: before.seen[1:]}
	k.forgot(before, after, "a", "worker")
	require.Empty(t, r.take())
	after.granted = before.granted
	k.forgot(before, after, "a", "worker")
	require.Contains(t, r.take(), "left 1 rows")

	heard := before
	heard.seen = []seenRow{{peer: "a", service: "worker", at: now.UnixNano()}, before.seen[1]}
	k.heard(before, heard, "a", "worker", now)
	require.Empty(t, r.take())
	heard.reports = before.reports[1:]
	k.heard(before, heard, "a", "worker", now)
	require.Contains(t, r.take(), "changed more than when it was heard")

	k.swept(before, time.Unix(0, 1).Add(time.Minute), time.Minute)
	require.Contains(t, r.take(), "worker on a is kept", "a service silent for as long as the policy keeps one")
	k.swept(before, time.Unix(0, 1).Add(time.Minute), time.Minute+time.Nanosecond)
	require.Empty(t, r.take())
}

func TestTheKernelRefusesNodesThatAdviseDifferentlyAtOneState(t *testing.T) {
	k, r := underKernel(t)
	st := held()
	one := view{node: "p1", at: st, advice: []answered{{service: "worker", resource: "r", here: true, within: bounds{least: 1}, candidates: []sighted{holdsA, holdsB, freeC}, carriers: 1}}}
	other := one
	other.node = "p2"
	k.agree([]view{one, other}, 3, 100)
	require.Empty(t, r.take())

	other.advice = []answered{{service: "worker", resource: "r", here: true, within: bounds{least: 1}, candidates: []sighted{holdsA, holdsB, freeC}, carriers: 2}}
	k.agree([]view{one, other}, 3, 100)
	require.Contains(t, r.take(), "p1 and p2 advise worker's r differently")
	moved := other
	moved.at = state{}
	k.agree([]view{one, moved}, 3, 100)
	require.NotContains(t, r.take(), "differently", "nodes at two states may answer two ways")
}

// A node's answer is rechecked within the bounds its resource was published with:
// up to its floor of nodes when that is more than the region's candidates, and no
// more carriers than its ceiling.
func TestTheKernelRefusesAnAnswerOutsideTheResourcesBounds(t *testing.T) {
	k, r := underKernel(t)
	st := held()
	answer := func(b bounds, carriers int, cs ...sighted) []view {
		return []view{{node: "p1", at: st, advice: []answered{{service: "worker", resource: "r", here: true, within: b, candidates: cs, carriers: carriers}}}}
	}
	k.agree(answer(bounds{least: 4}, 4, holdsA, holdsB, freeC, freeE), 3, 100)
	require.Empty(t, r.take())
	k.agree(answer(bounds{least: 1, most: 1}, 1, holdsA, holdsB, freeC), 3, 100)
	require.Empty(t, r.take())

	k.agree(answer(bounds{least: 4}, 4, holdsA, holdsB, freeC), 3, 100)
	require.Contains(t, r.take(), "names 3 nodes of the 4 asked")
	k.agree(answer(bounds{least: 1, most: 1}, 2, holdsA, holdsB, freeC), 3, 100)
	require.Contains(t, r.take(), "at most 1")
}

// Whether a resource is deployed here is the test's to say: one it did not deploy is
// answered with nothing even while nodes hold it, and one it did is answered from
// the state.
func TestTheKernelRefusesAnAnswerToWhatIsNotDeployedHere(t *testing.T) {
	k, r := underKernel(t)
	st := held()
	answer := func(here bool, carriers int, cs ...sighted) []view {
		return []view{{node: "p1", at: st, advice: []answered{{service: "worker", resource: "r", here: here, within: bounds{least: 1}, candidates: cs, carriers: carriers}}}}
	}
	k.agree(answer(false, 0), 3, 100)
	require.Empty(t, r.take())
	k.agree(answer(true, 1, holdsA, holdsB, freeC), 3, 100)
	require.Empty(t, r.take())

	k.agree(answer(false, 1, holdsA, holdsB, freeC), 3, 100)
	require.Contains(t, r.take(), "not deployed here")
	k.agree(answer(false, 1), 3, 100)
	require.Contains(t, r.take(), "not deployed here")
	k.agree(answer(true, 0), 3, 100)
	require.Contains(t, r.take(), "names holders [] where the database holds")
}

func TestTheKernelReadsWhatTheTestDeployed(t *testing.T) {
	deployments := map[string]*deployment{
		"p/prod": {here: true, resources: map[string]bounds{"r": {least: 2, most: 3}}},
		"q/prod": {resources: map[string]bounds{"r": {least: 1}}},
	}
	for resource, want := range map[string]answered{
		"api.example.com": {here: true, within: bounds{least: 1}},
		"p/prod":          {here: true, within: bounds{least: 1}},
		"p/prod/r":        {here: true, within: bounds{least: 2, most: 3}},
		"p/prod/s":        {},
		"p/dev/r":         {},
		"q/prod":          {},
		"q/prod/r":        {},
		"u/prod":          {},
	} {
		here, b := deployedHere(resource, deployments)
		require.Equal(t, want.here, here, resource)
		require.Equal(t, want.within, b, resource)
	}
}
