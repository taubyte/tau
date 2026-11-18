package result

import (
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// Cut is which regions views are cut by, once the project as it runs is known.
type Cut interface {
	Regions(flat map[string]any) schema.Regions
}

// NoRegions is the build with no regions: one view, `default`.
type NoRegions struct{}

func (NoRegions) Regions(map[string]any) schema.Regions { return schema.WithNoRegions() }

// Named is a preview of every region the project names.
type Named struct{}

func (Named) Regions(flat map[string]any) schema.Regions {
	return schema.Preview(schema.RegionsNamed(flat)...)
}

// Listed is a preview of exactly these regions.
type Listed []string

func (l Listed) Regions(map[string]any) schema.Regions { return schema.Preview(l...) }

// Views is { destinations, named, views: { <region>: { object, roles, empty } },
// notes, refused? }.
func Views(flat map[string]any, environment string, r schema.Regions) map[string]any {
	opts := []schema.AuditOption{schema.WithRegions(r)}
	if environment != "" {
		opts = append(opts, schema.AuditIn(environment))
	}
	views, findings, err := schema.Views(flat, opts...)
	return viewsResult(flat, r, views, findings, err)
}

func viewsResult(flat map[string]any, r schema.Regions, views map[string]schema.View, findings []schema.Finding, err error) map[string]any {
	notes := make([]map[string]any, 0, len(findings))
	for _, f := range findings {
		notes = append(notes, map[string]any{
			"severity": string(f.Severity), "kind": f.Kind, "name": f.Name,
			"scope": f.Scope, "title": f.Title, "detail": f.Detail, "id": f.ID,
		})
	}
	out := map[string]any{
		"destinations": r.Serves(),
		"named":        schema.RegionsNamed(flat),
		"notes":        notes,
	}
	if err != nil {
		out["refused"] = err.Error()
		return out
	}
	byRegion := map[string]any{}
	for region, v := range views {
		roles := map[string]any{}
		for id, role := range v.Roles {
			roles[id] = string(role)
		}
		byRegion[region] = map[string]any{"object": v.Object, "roles": roles, "empty": v.Empty()}
	}
	out["views"] = byRegion
	return out
}
