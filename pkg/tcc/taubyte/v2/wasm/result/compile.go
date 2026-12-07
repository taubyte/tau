// Package result is what the browser's tcc answers, as Go values. The wasm main only
// carries them across to JS, so everything here builds, tests and benchmarks natively.
package result

import (
	"context"
	"os"
	"strings"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/interp"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// Compile is compile(files, { branch, project, regions }) over a filesystem holding the
// project: the object as written, what lowering produced, findings, names, resources,
// scopes, relations, views and validations.
func Compile(fs fsys.FS, branch, project string, cut Cut) (*CompileResult, error) {
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch(branch), schema.WithProject(project))
	if err != nil {
		return nil, err
	}
	// AS WRITTEN, which is what the page shows and what the author is editing, and as it
	// runs, where lowered resources exist; the page needs both, so its editor never mixes
	// uneditable resources into what was written.
	obj, loweredObj, validations, err := c.AuthoredAndCompiled(context.Background())
	if err != nil {
		return nil, schema.Locate(err)
	}
	lowered := loweredObj.Flat()
	flat := obj.Flat()
	out := &CompileResult{
		Object:       flat[interp.ProjectKey],
		Indexes:      flat[interp.IndexesKey],
		LoweredFiles: map[string]string{},
	}

	// The documents the second pass wrote, as read back.
	if fs := c.LoweredFS(); fs != nil {
		fsys.Walk(fs, "/", func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil || info.IsDir() {
				return err
			}
			body, err := fs.ReadFile(path)
			if err != nil {
				return err
			}
			out.LoweredFiles[strings.TrimPrefix(path, "/")] = string(body)
			return nil
		})
	}

	// The audit runs here, not in the page, so its reasoning is not duplicated in
	// TypeScript. The stub resolver: what tcc cannot see, a browser cannot either.
	// Over what runs: a broken lowering is undeployable config.
	audit := schema.Audit(lowered, schema.StubResolver())
	out.Findings = findings(audit)

	// What nobody wrote and where it came from, for when a box is opened.
	rec := interp.LoweredOf(lowered)
	out.Lowered = Lowered{
		Produced:  make(map[string]Produced, len(rec.Resources)),
		Granted:   make([]Granted, 0, len(rec.Entries)),
		Resources: instances(schema.Resources(lowered)),
		Relations: relations(schema.Relations(lowered)),
	}
	for id, p := range rec.Resources {
		out.Lowered.Produced[id] = Produced{From: p.From, At: p.At, Kind: p.Kind, Name: p.Name, Scope: p.Scope}
	}
	for _, g := range rec.Entries {
		path := g.Path
		if path == nil {
			path = []string{}
		}
		out.Lowered.Granted = append(out.Lowered.Granted, Granted{On: g.On, Path: path, Value: g.Value, From: g.From})
	}

	// What each resource is reached at, assembled by the schema; the cloud's fqdn
	// stays absent. A drawing shows one name per resource: the first a zone injects
	// onto it, else the one generated for it.
	out.Names = map[string]Name{}
	for _, r := range schema.ReachableNames(flat) {
		if held, ok := out.Names[r.ID]; ok && (!held.Generated || r.Generated) {
			continue
		}
		out.Names[r.ID] = Name{Name: r.Name, Zone: r.Zone, Fqdn: r.Fqdn, Generated: r.Generated}
	}

	// The resources and their namespaces, from the schema's walk; the scopes, which
	// Resources() does not list; every relationship, already resolved.
	out.Resources = instances(schema.Resources(flat))
	out.Scopes = instances(schema.Scopes(flat))
	out.Relations = relations(schema.Relations(flat))

	// One view per region, cut as a deploy publishes.
	// The build with no regions is what the audit above already read under, so its
	// findings are the views' too.
	regions := cut.Regions(lowered)
	if _, none := cut.(NoRegions); none {
		views, notes, err := schema.ViewsAudited(lowered, audit, schema.WithRegions(regions))
		out.Views = viewsResult(lowered, regions, views, notes, err)
	} else {
		out.Views = Views(lowered, "", regions)
	}

	out.Validations = make([]Validation, 0, len(validations))
	for _, v := range validations {
		out.Validations = append(out.Validations, Validation{Key: v.Key, Value: v.Value, Validator: v.Validator})
	}
	return out, nil
}
