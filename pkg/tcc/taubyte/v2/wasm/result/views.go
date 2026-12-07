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

// Views is the views cut by region, refused or one per region.
func Views(flat map[string]any, environment string, r schema.Regions) ViewsResult {
	opts := []schema.AuditOption{schema.WithRegions(r)}
	if environment != "" {
		opts = append(opts, schema.AuditIn(environment))
	}
	views, notes, err := schema.Views(flat, opts...)
	return viewsResult(flat, r, views, notes, err)
}

func viewsResult(flat map[string]any, r schema.Regions, views map[string]schema.View, notes []schema.Finding, err error) ViewsResult {
	out := ViewsResult{
		Destinations: r.Serves(),
		Named:        schema.RegionsNamed(flat),
		Notes:        findings(notes),
	}
	if err != nil {
		out.Refused = err.Error()
		return out
	}
	out.Views = make(map[string]View, len(views))
	for region, v := range views {
		roles := v.Roles
		if roles == nil {
			roles = map[string]schema.Role{}
		}
		out.Views[region] = View{Object: v.Object, Roles: roles, Empty: v.Empty()}
	}
	return out
}
