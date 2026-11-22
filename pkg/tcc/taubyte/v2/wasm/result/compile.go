// Package result is what the browser's tcc answers, as Go values. The wasm main only
// carries them across to JS, so everything here builds, tests and benchmarks natively.
package result

import (
	"context"
	"os"
	"strings"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/tcc/interp"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// Compile is compile(files, { branch, project, regions }) over a filesystem holding the
// project: the object as written, what lowering produced, findings, names, resources,
// scopes, relations, views and validations.
func Compile(fs afero.Fs, branch, project string, cut Cut) (map[string]any, error) {
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch(branch), schema.WithProject(project))
	if err != nil {
		return nil, err
	}
	// AS WRITTEN, which is what the page shows and what the author is editing, and as it
	// runs, where lowered resources exist; the page needs both, so its editor never mixes
	// uneditable resources into what was written.
	obj, loweredObj, validations, err := c.AuthoredAndCompiled(context.Background())
	if err != nil {
		return nil, err
	}
	lowered := loweredObj.Flat()

	// The documents the second pass wrote, as read back; nil when nothing lowers.
	loweredFiles := map[string]any{}
	if fs := c.LoweredFS(); fs != nil {
		afero.Walk(fs, "/", func(path string, info os.FileInfo, err error) error {
			if err != nil || info == nil || info.IsDir() {
				return err
			}
			body, err := afero.ReadFile(fs, path)
			if err != nil {
				return err
			}
			loweredFiles[strings.TrimPrefix(path, "/")] = string(body)
			return nil
		})
	}

	// Flat() is { object, indexes }, siblings of validations, as the client's
	// CompileResult declares.
	flat := obj.Flat()
	out := map[string]any{}
	for k, v := range flat {
		out[k] = v
	}
	root, _ := flat["object"].(map[string]any)
	if root == nil {
		root = flat
	}
	if id, ok := root["id"].(string); ok && id != "" {
		out["projectLabel"] = schema.ProjectLabel(id)
	}
	// The audit runs here, not in the page, so its reasoning is not duplicated in
	// TypeScript. The stub resolver: what tcc cannot see, a browser cannot either.
	flatObj := obj.Flat()
	// Over what runs: a broken lowering is undeployable config.
	findings := schema.Audit(lowered, schema.StubResolver())
	found := make([]map[string]any, 0, len(findings))
	for _, f := range findings {
		found = append(found, map[string]any{
			"severity": string(f.Severity), "kind": f.Kind, "name": f.Name,
			"scope": f.Scope, "title": f.Title, "detail": f.Detail, "id": f.ID,
		})
	}
	out["findings"] = found
	out["loweredFiles"] = loweredFiles

	// What nobody wrote and where it came from, for when a box is opened.
	rec := interp.LoweredOf(lowered)
	made := map[string]any{}
	for id, p := range rec.Resources {
		made[id] = map[string]any{
			"from": p.From, "at": p.At, "kind": p.Kind, "name": p.Name, "scope": p.Scope,
		}
	}
	granted := []map[string]any{}
	for _, g := range rec.Entries {
		path := make([]any, 0, len(g.Path))
		for _, seg := range g.Path {
			path = append(path, seg)
		}
		granted = append(granted, map[string]any{
			"on": g.On, "path": path, "value": g.Value, "from": g.From,
		})
	}
	loweredResources := []map[string]any{}
	for _, r := range schema.Resources(lowered) {
		loweredResources = append(loweredResources, map[string]any{
			"id": r.ID, "kind": r.Kind, "name": r.Name, "scope": r.Scope, "fields": r.Fields,
		})
	}
	loweredRelations := []map[string]any{}
	for _, r := range schema.Relations(lowered) {
		loweredRelations = append(loweredRelations, map[string]any{
			"from": r.From, "to": r.To, "kind": r.Kind,
			"verb": r.Verb, "effect": r.Effect, "class": string(r.Class),
		})
	}
	out["lowered"] = map[string]any{
		"produced": made, "granted": granted,
		"resources": loweredResources, "relations": loweredRelations,
	}

	// What each resource is reached at, assembled by the schema; the cloud's fqdn
	// stays absent. A drawing shows one name per resource: the first a zone injects
	// onto it, else the one generated for it.
	names := map[string]any{}
	for _, r := range schema.ReachableNames(flatObj) {
		if held, ok := names[r.ID].(map[string]any); ok && (held["generated"] == false || r.Generated) {
			continue
		}
		names[r.ID] = map[string]any{
			"name": r.Name, "zone": r.Zone, "fqdn": r.Fqdn, "generated": r.Generated,
		}
	}
	out["names"] = names

	// The resources and their namespaces, from the schema's walk.
	res := []map[string]any{}
	for _, r := range schema.Resources(flatObj) {
		res = append(res, map[string]any{
			"id": r.ID, "kind": r.Kind, "name": r.Name, "scope": r.Scope, "fields": r.Fields,
		})
	}
	out["resources"] = res

	// The scopes, which Resources() does not list, with their kinds for filling
	// LayoutOf().Scope.
	scopes := []map[string]any{}
	for _, s := range schema.Scopes(flatObj) {
		scopes = append(scopes, map[string]any{
			"id": s.ID, "kind": s.Kind, "name": s.Name, "scope": s.Scope, "fields": s.Fields,
		})
	}
	out["scopes"] = scopes

	// Every relationship, already resolved.
	rels := []map[string]any{}
	for _, r := range schema.Relations(flatObj) {
		rels = append(rels, map[string]any{
			"from": r.From, "to": r.To, "kind": r.Kind,
			"verb": r.Verb, "effect": r.Effect, "class": string(r.Class),
		})
	}
	out["relations"] = rels

	// One view per region, cut as a deploy publishes.
	// The build with no regions is what the audit above already read under, so its
	// findings are the views' too.
	regions := cut.Regions(lowered)
	if _, none := cut.(NoRegions); none {
		views, notes, err := schema.ViewsAudited(lowered, findings, schema.WithRegions(regions))
		out["views"] = viewsResult(lowered, regions, views, notes, err)
	} else {
		out["views"] = Views(lowered, "", regions)
	}

	// Always present, empty when there are none: the client types it as a list.
	vs := make([]map[string]any, 0, len(validations))
	for _, v := range validations {
		vs = append(vs, map[string]any{"key": v.Key, "value": v.Value, "validator": v.Validator})
	}
	out["validations"] = vs
	return out, nil
}
