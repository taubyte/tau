package manifests

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// A deploy publishes the whole compiled object and one view per destination: the
// part a place running part of the project holds. A view is bytes under a name.
//
//	o/<id>                                                 every object: views, the whole one, the manifest
//	m/<project>/<env>/<revision>/<manifest>                one revision's manifest
//	d/<destination>/<project>/<env>/<revision>/<manifest>  that destination is in it
//
// The manifest is an object named by its content, saying which object each
// destination of one revision holds and which is the whole. Nothing is rewritten.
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
// ErrNoView.

var (
	// ErrNoView is a destination the current revision of a deployment does not list.
	ErrNoView = errors.New("manifests: this deployment holds no view for that destination")

	// ErrNoDestination is a view with no destination name.
	ErrNoDestination = errors.New("manifests: a view with no destination addresses nothing")
)

const (
	manifestPrefix    = "m" + sep
	destinationPrefix = "d" + sep
	// revisionWidth is a uint64's widest decimal.
	revisionWidth = 20
)

// View is one destination's object, as a publisher hands it over.
type View struct {
	Destination string
	Compiled    []byte
	// Hosts are the names the destination answers on, among the publication's.
	Hosts []string
}

// Manifest is one revision of one deployment: the whole object and every view.
type Manifest struct {
	Project, Environment string
	Revision             uint64
	// Object is the whole compiled object.
	Object ObjectID
	// Whole is a publication nobody cut: every destination reads Object.
	Whole bool
	// Views is each destination's object.
	Views map[string]ObjectID
	// Hosts is the names each destination answers on, sorted; a whole publication's
	// under "".
	Hosts map[string][]string
}

// ViewPointer is what one destination of one deployment runs now.
type ViewPointer struct {
	Object   ObjectID
	Revision uint64
	// Manifest is the revision's manifest, which names the whole object beside it.
	Manifest ObjectID
	// Hosts are the names the destination answers on at this revision.
	Hosts []string
}

// Assignment is a deployment a destination holds a view of.
type Assignment struct {
	Project, Environment string
	View                 ViewPointer
}

func revisionSegment(r uint64) string {
	return fmt.Sprintf("%0*d", revisionWidth, r)
}

func manifestKey(project, environment string, revision uint64, id ObjectID) string {
	return manifestPrefix + project + sep + environment + sep + revisionSegment(revision) + sep + string(id)
}

func destinationKey(destination, project, environment string, revision uint64, id ObjectID) string {
	return destinationPrefix + destination + sep + project + sep + environment + sep + revisionSegment(revision) + sep + string(id)
}

// encodeManifest is one line per fact, sorted, so the same manifest is the same bytes
// and the same content address on every node. Nothing outside this package reads it.
func encodeManifest(m Manifest) []byte {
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
	return []byte(b.String())
}

func decodeManifest(b []byte) (Manifest, error) {
	m := Manifest{Views: map[string]ObjectID{}}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) == 0 || lines[0] != "manifest 1" {
		return Manifest{}, fmt.Errorf("%w: not a manifest", ErrMalformedPointer)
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
				return Manifest{}, fmt.Errorf("%w: manifest revision %q", ErrMalformedPointer, rest)
			}
			m.Revision = r
		case "object":
			m.Object = ObjectID(rest)
		case "whole":
			m.Whole = true
		case "view":
			d, id, ok := strings.Cut(rest, " ")
			if !ok || d == "" || id == "" {
				return Manifest{}, fmt.Errorf("%w: manifest view %q", ErrMalformedPointer, rest)
			}
			m.Views[d] = ObjectID(id)
		case "host":
			d, h, ok := strings.Cut(rest, " ")
			if !ok {
				d, h = "", rest
			}
			if h == "" {
				return Manifest{}, fmt.Errorf("%w: manifest host %q", ErrMalformedPointer, rest)
			}
			if m.Hosts == nil {
				m.Hosts = map[string][]string{}
			}
			m.Hosts[d] = append(m.Hosts[d], h)
		default:
			return Manifest{}, fmt.Errorf("%w: manifest line %q", ErrMalformedPointer, line)
		}
	}
	if m.Object == "" {
		return Manifest{}, fmt.Errorf("%w: a manifest naming no object", ErrMalformedPointer)
	}
	return m, nil
}

// publishViews writes a revision's views and its manifest, and indexes both. The whole
// object is already stored. It runs before the pointer moves, so a pointer always has a
// manifest behind it.
func (r *State) publishViews(ctx context.Context, p Publication, object ObjectID) error {
	m := Manifest{Project: p.Project, Environment: p.Environment, Revision: p.Revision, Object: object,
		Whole: p.Views == nil, Views: map[string]ObjectID{}, Hosts: map[string][]string{}}
	if m.Whole {
		hosts, err := canonicalHosts(p.Hosts)
		if err != nil {
			return err
		}
		if len(hosts) > 0 {
			m.Hosts[""] = hosts
		}
	}
	for _, v := range p.Views {
		if err := checkName(v.Destination, ErrNoDestination); err != nil {
			return err
		}
		if len(v.Compiled) == 0 {
			return fmt.Errorf("%w: the view for %s", ErrEmptyObject, v.Destination)
		}
		if _, dup := m.Views[v.Destination]; dup {
			return fmt.Errorf("manifests: two views for %s", v.Destination)
		}
		id := IDOf(v.Compiled)
		if err := r.store.Put(ctx, objectKey(id), v.Compiled); err != nil {
			return fmt.Errorf("manifests: storing the view for %s: %w", v.Destination, err)
		}
		m.Views[v.Destination] = id
		hosts, err := canonicalHosts(v.Hosts)
		if err != nil {
			return err
		}
		if len(hosts) > 0 {
			m.Hosts[v.Destination] = hosts
		}
	}

	body := encodeManifest(m)
	id := IDOf(body)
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
	id       ObjectID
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
		out = append(out, entry{revision: n, id: ObjectID(id)})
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
func (r *State) manifest(ctx context.Context, id ObjectID) (Manifest, bool, error) {
	b, ok, err := r.store.Get(ctx, objectKey(id))
	if err != nil || !ok {
		return Manifest{}, false, err
	}
	m, err := decodeManifest(b)
	if err != nil {
		return Manifest{}, false, err
	}
	return m, true, nil
}

func (r *State) has(ctx context.Context, id ObjectID) (bool, error) {
	_, ok, err := r.store.Get(ctx, objectKey(id))
	return ok, err
}

// Manifest is the current revision of a deployment: the newest whose manifest has
// arrived.
func (r *State) Manifest(ctx context.Context, project, environment string) (Manifest, ObjectID, error) {
	if err := checkName(project, ErrNoProject); err != nil {
		return Manifest{}, "", err
	}
	if err := checkName(environment, ErrNoEnvironment); err != nil {
		return Manifest{}, "", err
	}
	entries, err := r.entriesUnder(ctx, manifestPrefix+project+sep+environment+sep)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("manifests: listing %s/%s's revisions: %w", project, environment, err)
	}
	for _, e := range entries {
		m, ok, err := r.manifest(ctx, e.id)
		if err != nil {
			return Manifest{}, "", err
		}
		if ok {
			return m, e.id, nil
		}
	}
	return Manifest{}, "", fmt.Errorf("%w: %s/%s", ErrNotPublished, project, environment)
}

// ResolveView is the read a destination makes: which object it holds of this
// deployment, now. The newest manifest decides whether the destination belongs at
// all (else ErrNoView, which is how a withdrawn deployment stops being served); if
// its view has not arrived, the newest revision whose view has is read.
func (r *State) ResolveView(ctx context.Context, project, environment, destination string) (ViewPointer, error) {
	if err := checkName(destination, ErrNoDestination); err != nil {
		return ViewPointer{}, err
	}
	if err := checkName(project, ErrNoProject); err != nil {
		return ViewPointer{}, err
	}
	if err := checkName(environment, ErrNoEnvironment); err != nil {
		return ViewPointer{}, err
	}
	entries, err := r.entriesUnder(ctx, manifestPrefix+project+sep+environment+sep)
	if err != nil {
		return ViewPointer{}, fmt.Errorf("manifests: listing %s/%s's revisions: %w", project, environment, err)
	}
	decided := false
	for _, e := range entries {
		m, ok, err := r.manifest(ctx, e.id)
		if err != nil {
			return ViewPointer{}, err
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
			return ViewPointer{}, fmt.Errorf("%w: %s/%s at revision %d does not list %s", ErrNoView, project, environment, m.Revision, destination)
		}
		decided = true
		if !listed {
			continue
		}
		arrived, err := r.has(ctx, id)
		if err != nil {
			return ViewPointer{}, err
		}
		if arrived {
			return ViewPointer{Object: id, Revision: m.Revision, Manifest: e.id, Hosts: hosts}, nil
		}
	}
	return ViewPointer{}, fmt.Errorf("%w: %s/%s for %s", ErrNotPublished, project, environment, destination)
}

// Assigned is every deployment a destination currently holds a view of, sorted, read
// from its own prefix. The current manifest decides membership, so a withdrawn
// deployment is not listed though its old rows remain.
func (r *State) Assigned(ctx context.Context, destination string) ([]Assignment, error) {
	if err := checkName(destination, ErrNoDestination); err != nil {
		return nil, err
	}
	prefix := destinationPrefix + destination + sep
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("manifests: listing what %s holds: %w", destination, err)
	}
	seen := map[Deployment]bool{}
	for _, key := range keys {
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		parts := strings.Split(rest, sep)
		if len(parts) != 4 || parts[0] == "" || parts[1] == "" {
			continue
		}
		seen[Deployment{Project: parts[0], Environment: parts[1]}] = true
	}
	deployments := make([]Deployment, 0, len(seen))
	for d := range seen {
		deployments = append(deployments, d)
	}
	sort.Slice(deployments, func(i, j int) bool { return deployments[i].String() < deployments[j].String() })

	var out []Assignment
	for _, d := range deployments {
		v, err := r.ResolveView(ctx, d.Project, d.Environment, destination)
		switch {
		case err == nil:
			out = append(out, Assignment{Project: d.Project, Environment: d.Environment, View: v})
		case errors.Is(err, ErrNoView), errors.Is(err, ErrNotPublished):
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
	ResolveView(ctx context.Context, project, environment, destination string) (ViewPointer, error)
	Object(ctx context.Context, id ObjectID) ([]byte, error)
}, destination string) Source {
	return inRegion{r: r, destination: destination}
}

type inRegion struct {
	r interface {
		ResolveView(ctx context.Context, project, environment, destination string) (ViewPointer, error)
		Object(ctx context.Context, id ObjectID) ([]byte, error)
	}
	destination string
}

func (v inRegion) Resolve(ctx context.Context, project, environment string) (Pointer, error) {
	p, err := v.r.ResolveView(ctx, project, environment, v.destination)
	if err != nil {
		return Pointer{}, err
	}
	return Pointer{Object: p.Object, Revision: p.Revision, Hosts: p.Hosts}, nil
}

func (v inRegion) Object(ctx context.Context, id ObjectID) ([]byte, error) {
	return v.r.Object(ctx, id)
}
