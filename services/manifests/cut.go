package manifests

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/taubyte/tau/services/manifests/client"
)

// A deploy publishes the whole compiled object and one view per destination: the
// part a place running part of the project holds. A view is bytes under a name.
//
//	o/<id>                                                 every object: views, the whole one, the manifest
//	m/<project>/<env>/<revision>/<manifest>                one revision's manifest
//	d/<destination>/<project>/<env>/<revision>/<manifest>  that destination is in it
//
// The manifest is an object named by its content, saying which object each
// destination of one revision holds, which is the whole, and the commit each built
// resource runs. Nothing is rewritten: a code push publishes a revision of its own.
//
// Publish's lock is per process, so two nodes publishing at once are unordered.
// Every key carries the manifest's address, so two publishes write two entries, and
// the current one is resolved on read: highest revision, then lowest manifest id.
// The revision is zero-padded so byte order is numeric order.
//
// Replication delivers rows in any order, so a reader that finds the newest revision
// incomplete reads the newest whole one instead.
//
// A destination a revision lists holds a view even when it is empty: that is how
// it learns a resource was removed. Asking for an unlisted destination's view is
// client.ErrNoView.

const (
	manifestPrefix    = "m" + sep
	destinationPrefix = "d" + sep
	// revisionWidth is a uint64's widest decimal.
	revisionWidth = 20
)

func revisionSegment(r uint64) string {
	return fmt.Sprintf("%0*d", revisionWidth, r)
}

func manifestKey(project, environment string, revision uint64, id client.ObjectID) string {
	return manifestPrefix + project + sep + environment + sep + revisionSegment(revision) + sep + string(id)
}

func destinationKey(destination, project, environment string, revision uint64, id client.ObjectID) string {
	return destinationPrefix + destination + sep + project + sep + environment + sep + revisionSegment(revision) + sep + string(id)
}

// encodeManifest is one line per fact, sorted, so the same manifest is the same bytes
// and the same content address on every node. Nothing outside this package reads it.
func encodeManifest(m client.Manifest) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "manifest 1\nproject %s\nenvironment %s\nrevision %d\nobject %s\n", m.Project, m.Environment, m.Revision, m.Object)
	if m.Whole {
		b.WriteString("whole\n")
	}
	dests := make([]string, 0, len(m.Views))
	for d := range m.Views {
		dests = append(dests, d)
	}
	sort.Strings(dests)
	for _, d := range dests {
		fmt.Fprintf(&b, "view %s %s\n", d, m.Views[d])
	}
	named := make([]string, 0, len(m.Hosts))
	for d := range m.Hosts {
		named = append(named, d)
	}
	sort.Strings(named)
	for _, d := range named {
		for _, h := range m.Hosts[d] {
			if d == "" {
				fmt.Fprintf(&b, "host %s\n", h)
			} else {
				fmt.Fprintf(&b, "host %s %s\n", d, h)
			}
		}
	}
	built := make([]string, 0, len(m.Builds))
	for resource := range m.Builds {
		built = append(built, resource)
	}
	sort.Strings(built)
	for _, resource := range built {
		fmt.Fprintf(&b, "build %s %s\n", resource, m.Builds[resource])
	}
	return []byte(b.String())
}

// checkBuilds refuses a build that names no resource or no commit, or that a
// manifest's line could not hold.
func checkBuilds(builds map[string]string) error {
	for resource, commit := range builds {
		for _, s := range []string{resource, commit} {
			if s == "" || strings.ContainsFunc(s, unicode.IsSpace) {
				return fmt.Errorf("%w: %q runs %q", client.ErrNoBuild, resource, commit)
			}
		}
	}
	return nil
}

func decodeManifest(b []byte) (client.Manifest, error) {
	m := client.Manifest{Views: map[string]client.ObjectID{}}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) == 0 || lines[0] != "manifest 1" {
		return client.Manifest{}, fmt.Errorf("%w: not a manifest", client.ErrMalformedPointer)
	}
	for _, line := range lines[1:] {
		word, rest, _ := strings.Cut(line, " ")
		switch word {
		case "project":
			m.Project = rest
		case "environment":
			m.Environment = rest
		case "revision":
			r, err := strconv.ParseUint(rest, 10, 64)
			if err != nil {
				return client.Manifest{}, fmt.Errorf("%w: manifest revision %q", client.ErrMalformedPointer, rest)
			}
			m.Revision = r
		case "object":
			m.Object = client.ObjectID(rest)
		case "whole":
			m.Whole = true
		case "view":
			d, id, ok := strings.Cut(rest, " ")
			if !ok || d == "" || id == "" {
				return client.Manifest{}, fmt.Errorf("%w: manifest view %q", client.ErrMalformedPointer, rest)
			}
			m.Views[d] = client.ObjectID(id)
		case "host":
			d, h, ok := strings.Cut(rest, " ")
			if !ok {
				d, h = "", rest
			}
			if h == "" {
				return client.Manifest{}, fmt.Errorf("%w: manifest host %q", client.ErrMalformedPointer, rest)
			}
			if m.Hosts == nil {
				m.Hosts = map[string][]string{}
			}
			m.Hosts[d] = append(m.Hosts[d], h)
		case "build":
			resource, commit, ok := strings.Cut(rest, " ")
			if !ok || resource == "" || commit == "" {
				return client.Manifest{}, fmt.Errorf("%w: manifest build %q", client.ErrMalformedPointer, rest)
			}
			if m.Builds == nil {
				m.Builds = map[string]string{}
			}
			m.Builds[resource] = commit
		default:
			return client.Manifest{}, fmt.Errorf("%w: manifest line %q", client.ErrMalformedPointer, line)
		}
	}
	if m.Object == "" {
		return client.Manifest{}, fmt.Errorf("%w: a manifest naming no object", client.ErrMalformedPointer)
	}
	return m, nil
}

// manifestOf is the manifest publishing p makes, object its whole compiled project.
func manifestOf(p client.Publication, object client.ObjectID) (client.Manifest, error) {
	m := client.Manifest{Project: p.Project, Environment: p.Environment, Revision: p.Revision, Object: object,
		Whole: p.Views == nil, Views: map[string]client.ObjectID{}, Hosts: map[string][]string{}, Builds: p.Builds}
	if m.Whole {
		hosts, err := canonicalHosts(p.Hosts)
		if err != nil {
			return client.Manifest{}, err
		}
		if len(hosts) > 0 {
			m.Hosts[""] = hosts
		}
	}
	for _, v := range p.Views {
		if err := checkName(v.Destination, client.ErrNoDestination); err != nil {
			return client.Manifest{}, err
		}
		if len(v.Compiled) == 0 {
			return client.Manifest{}, fmt.Errorf("%w: the view for %s", client.ErrEmptyObject, v.Destination)
		}
		if _, dup := m.Views[v.Destination]; dup {
			return client.Manifest{}, fmt.Errorf("manifests: two views for %s", v.Destination)
		}
		m.Views[v.Destination] = client.IDOf(v.Compiled)
		hosts, err := canonicalHosts(v.Hosts)
		if err != nil {
			return client.Manifest{}, err
		}
		if len(hosts) > 0 {
			m.Hosts[v.Destination] = hosts
		}
	}
	return m, nil
}

// publishViews writes a revision's views and its manifest, and indexes both. The whole
// object is already stored. It runs before the pointer moves, so a pointer always has a
// manifest behind it.
func (r *State) publishViews(ctx context.Context, p client.Publication, object client.ObjectID) error {
	m, err := manifestOf(p, object)
	if err != nil {
		return err
	}
	for _, v := range p.Views {
		if err := r.store.Put(ctx, objectKey(m.Views[v.Destination]), v.Compiled); err != nil {
			return fmt.Errorf("manifests: storing the view for %s: %w", v.Destination, err)
		}
	}

	body := encodeManifest(m)
	id := client.IDOf(body)
	if err := r.store.Put(ctx, objectKey(id), body); err != nil {
		return fmt.Errorf("manifests: storing the manifest: %w", err)
	}
	// The destinations before the manifest's own row, so a destination and a reader
	// agree as soon as either sees the manifest.
	for d := range m.Views {
		if err := r.store.Put(ctx, destinationKey(d, p.Project, p.Environment, p.Revision, id), nil); err != nil {
			return fmt.Errorf("manifests: assigning %s/%s to %s: %w", p.Project, p.Environment, d, err)
		}
	}
	if err := r.store.Put(ctx, manifestKey(p.Project, p.Environment, p.Revision, id), nil); err != nil {
		return fmt.Errorf("manifests: indexing the manifest: %w", err)
	}
	return nil
}

// entry is one index row, read back: a revision and the object it names.
type entry struct {
	revision uint64
	id       client.ObjectID
}

// entriesUnder reads `<prefix><revision>/<id>` rows, newest first and, among equal
// revisions, lowest id first — the one order every node agrees on.
func (r *State) entriesUnder(ctx context.Context, prefix string) ([]entry, error) {
	out, _, err := r.listEntries(ctx, prefix)
	return out, err
}

// listEntries is entriesUnder and how many keys the prefix held, rows or not.
func (r *State) listEntries(ctx context.Context, prefix string) ([]entry, int, error) {
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return nil, 0, err
	}
	var out []entry
	for _, key := range keys {
		// cut wherever the prefix is: a store answers with its own normalised key
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		rev, id, ok := strings.Cut(rest, sep)
		if !ok || len(rev) != revisionWidth || id == "" || strings.Contains(id, sep) {
			continue
		}
		n, err := strconv.ParseUint(rev, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, entry{revision: n, id: client.ObjectID(id)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].revision != out[j].revision {
			return out[i].revision > out[j].revision
		}
		return out[i].id < out[j].id
	})
	return out, len(keys), nil
}

// manifest reads one manifest, reporting whether it has arrived.
func (r *State) manifest(ctx context.Context, id client.ObjectID) (client.Manifest, bool, error) {
	b, ok, err := r.store.Get(ctx, objectKey(id))
	if err != nil || !ok {
		return client.Manifest{}, false, err
	}
	m, err := decodeManifest(b)
	if err != nil {
		return client.Manifest{}, false, err
	}
	return m, true, nil
}

func (r *State) has(ctx context.Context, id client.ObjectID) (bool, error) {
	_, ok, err := r.store.Get(ctx, objectKey(id))
	return ok, err
}

// Manifest is the current revision of a deployment: the newest whose manifest has
// arrived.
func (r *State) Manifest(ctx context.Context, project, environment string) (client.Manifest, client.ObjectID, error) {
	if err := checkName(project, client.ErrNoProject); err != nil {
		return client.Manifest{}, "", err
	}
	if err := checkName(environment, client.ErrNoEnvironment); err != nil {
		return client.Manifest{}, "", err
	}
	entries, err := r.entriesUnder(ctx, manifestPrefix+project+sep+environment+sep)
	if err != nil {
		return client.Manifest{}, "", fmt.Errorf("manifests: listing %s/%s's revisions: %w", project, environment, err)
	}
	for _, e := range entries {
		m, ok, err := r.manifest(ctx, e.id)
		if err != nil {
			return client.Manifest{}, "", err
		}
		if ok {
			return m, e.id, nil
		}
	}
	return client.Manifest{}, "", fmt.Errorf("%w: %s/%s", client.ErrNotPublished, project, environment)
}

// Revisions is every revision of a deployment kept here whose manifest has arrived,
// newest first.
func (r *State) Revisions(ctx context.Context, project, environment string) ([]client.Revision, error) {
	if err := checkName(project, client.ErrNoProject); err != nil {
		return nil, err
	}
	if err := checkName(environment, client.ErrNoEnvironment); err != nil {
		return nil, err
	}
	entries, err := r.entriesUnder(ctx, manifestPrefix+project+sep+environment+sep)
	if err != nil {
		return nil, fmt.Errorf("manifests: listing %s/%s's revisions: %w", project, environment, err)
	}
	var out []client.Revision
	for _, e := range entries {
		m, ok, err := r.manifest(ctx, e.id)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, client.Revision{Manifest: m, ID: e.id})
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s/%s", client.ErrNotPublished, project, environment)
	}
	return out, nil
}

// ResolveView is the read a destination makes: which object it holds of this
// deployment, now. The newest manifest decides whether the destination belongs at
// all (else client.ErrNoView, which is how a withdrawn deployment stops being served); if
// its view has not arrived, the newest revision whose view has is read.
func (r *State) ResolveView(ctx context.Context, project, environment, destination string) (client.ViewPointer, error) {
	if err := checkName(destination, client.ErrNoDestination); err != nil {
		return client.ViewPointer{}, err
	}
	if err := checkName(project, client.ErrNoProject); err != nil {
		return client.ViewPointer{}, err
	}
	if err := checkName(environment, client.ErrNoEnvironment); err != nil {
		return client.ViewPointer{}, err
	}
	entries, err := r.entriesUnder(ctx, manifestPrefix+project+sep+environment+sep)
	if err != nil {
		return client.ViewPointer{}, fmt.Errorf("manifests: listing %s/%s's revisions: %w", project, environment, err)
	}
	decided := false
	for _, e := range entries {
		m, ok, err := r.manifest(ctx, e.id)
		if err != nil {
			return client.ViewPointer{}, err
		}
		if !ok {
			continue
		}
		id, listed := m.Views[destination]
		hosts := m.Hosts[destination]
		if m.Whole {
			id, listed, hosts = m.Object, true, m.Hosts[""]
		}
		if !decided && !listed {
			return client.ViewPointer{}, fmt.Errorf("%w: %s/%s at revision %d does not list %s", client.ErrNoView, project, environment, m.Revision, destination)
		}
		decided = true
		if !listed {
			continue
		}
		arrived, err := r.has(ctx, id)
		if err != nil {
			return client.ViewPointer{}, err
		}
		if arrived {
			return client.ViewPointer{Object: id, Revision: m.Revision, Manifest: e.id, Hosts: hosts, Builds: m.Builds}, nil
		}
	}
	return client.ViewPointer{}, fmt.Errorf("%w: %s/%s for %s", client.ErrNotPublished, project, environment, destination)
}

// Assigned is every deployment a destination currently holds a view of, sorted, read
// from its own prefix. The current manifest decides membership, so a withdrawn
// deployment is not listed though its old rows remain.
func (r *State) Assigned(ctx context.Context, destination string) ([]client.Assignment, error) {
	if err := checkName(destination, client.ErrNoDestination); err != nil {
		return nil, err
	}
	prefix := destinationPrefix + destination + sep
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("manifests: listing what %s holds: %w", destination, err)
	}
	seen := map[client.Deployment]bool{}
	for _, key := range keys {
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		parts := strings.Split(rest, sep)
		if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
			continue
		}
		seen[client.Deployment{Project: parts[0], Environment: parts[1]}] = true
	}
	deployments := make([]client.Deployment, 0, len(seen))
	for d := range seen {
		deployments = append(deployments, d)
	}
	sort.Slice(deployments, func(i, j int) bool { return deployments[i].String() < deployments[j].String() })

	var out []client.Assignment
	for _, d := range deployments {
		v, err := r.ResolveView(ctx, d.Project, d.Environment, destination)
		switch {
		case err == nil:
			out = append(out, client.Assignment{Project: d.Project, Environment: d.Environment, View: v})
		case errors.Is(err, client.ErrNoView), errors.Is(err, client.ErrNotPublished):
		default:
			return nil, err
		}
	}
	return out, nil
}

// InRegion is a Source that reads one destination's views: what a node serving that
// destination reads everything through, so every consumer of the cache gets the view
// without knowing there is one.
func InRegion(r interface {
	ResolveView(ctx context.Context, project, environment, destination string) (client.ViewPointer, error)
	Object(ctx context.Context, id client.ObjectID) ([]byte, error)
}, destination string) client.Source {
	return inRegion{r: r, destination: destination}
}

type inRegion struct {
	r interface {
		ResolveView(ctx context.Context, project, environment, destination string) (client.ViewPointer, error)
		Object(ctx context.Context, id client.ObjectID) ([]byte, error)
	}
	destination string
}

func (v inRegion) Resolve(ctx context.Context, project, environment string) (client.Pointer, error) {
	p, err := v.r.ResolveView(ctx, project, environment, v.destination)
	if err != nil {
		return client.Pointer{}, err
	}
	return client.Pointer{Object: p.Object, Revision: p.Revision, Hosts: p.Hosts, Builds: p.Builds}, nil
}

func (v inRegion) Object(ctx context.Context, id client.ObjectID) ([]byte, error) {
	return v.r.Object(ctx, id)
}
