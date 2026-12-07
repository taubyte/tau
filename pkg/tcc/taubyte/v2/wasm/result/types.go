package result

import (
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// CompileResult is compile's answer, keyed as the client reads it.
type CompileResult struct {
	// Object and Indexes are the compiled object as written, as Flat() keys them.
	Object  any `json:"object,omitzero"`
	Indexes any `json:"indexes,omitzero"`
	// Findings are the audit's, over what runs.
	Findings []Finding `json:"findings"`
	// LoweredFiles are the documents the second pass wrote, by path.
	LoweredFiles map[string]string `json:"loweredFiles"`
	Lowered      Lowered           `json:"lowered"`
	// Names is the one name a drawing shows for each resource, by id.
	Names       map[string]Name `json:"names"`
	Resources   []Instance      `json:"resources"`
	Scopes      []Instance      `json:"scopes"`
	Relations   []Relation      `json:"relations"`
	Views       ViewsResult     `json:"views"`
	Validations []Validation    `json:"validations"`
}

// Finding is one audit finding.
type Finding struct {
	Severity schema.Severity `json:"severity"`
	Kind     string          `json:"kind"`
	Name     string          `json:"name"`
	Scope    string          `json:"scope"`
	Title    string          `json:"title"`
	Detail   string          `json:"detail"`
	ID       string          `json:"id"`
}

// Lowered is what nobody wrote and where it came from.
type Lowered struct {
	Produced  map[string]Produced `json:"produced"`
	Granted   []Granted           `json:"granted"`
	Resources []Instance          `json:"resources"`
	Relations []Relation          `json:"relations"`
}

// Produced is a resource a lowering made.
type Produced struct {
	From  string `json:"from"`
	At    string `json:"at"`
	Kind  string `json:"kind"`
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

// Granted is a value a lowering wrote into a resource somebody did write.
type Granted struct {
	On    string   `json:"on"`
	Path  []string `json:"path"`
	Value string   `json:"value"`
	From  string   `json:"from"`
}

// Instance is a resource or a scope.
type Instance struct {
	ID     string         `json:"id"`
	Kind   string         `json:"kind"`
	Name   string         `json:"name"`
	Scope  string         `json:"scope"`
	Fields map[string]any `json:"fields"`
}

// Relation is one relationship, already resolved.
type Relation struct {
	From  string       `json:"from"`
	To    string       `json:"to"`
	Kind  string       `json:"kind"`
	Verb  string       `json:"verb"`
	Class schema.Class `json:"class"`
	By    Declarer     `json:"by"`
}

// Declarer is the resource a relation is written in and the authored field writing it.
type Declarer struct {
	Resource string   `json:"resource"`
	Field    []string `json:"field"`
}

// Name is what a resource is reached at.
type Name struct {
	Name      string `json:"name"`
	Zone      string `json:"zone"`
	Fqdn      string `json:"fqdn"`
	Generated bool   `json:"generated"`
}

// Validation is a check tcc cannot run itself, left to the cloud.
type Validation struct {
	Key       string `json:"key"`
	Value     any    `json:"value"`
	Validator string `json:"validator"`
}

// ViewsResult is the views cut by region: refused, or one view each.
type ViewsResult struct {
	Destinations []string  `json:"destinations"`
	Named        []string  `json:"named"`
	Notes        []Finding `json:"notes"`
	Refused      string    `json:"refused,omitempty"`
	// Views is absent when the cut was refused.
	Views map[string]View `json:"views,omitzero"`
}

// View is one region's projection.
type View struct {
	Object map[string]any         `json:"object"`
	Roles  map[string]schema.Role `json:"roles"`
	Empty  bool                   `json:"empty"`
}

func findings(in []schema.Finding) []Finding {
	out := make([]Finding, 0, len(in))
	for _, f := range in {
		out = append(out, Finding{
			Severity: f.Severity, Kind: f.Kind, Name: f.Name, Scope: f.Scope, Title: f.Title, Detail: f.Detail, ID: f.ID,
		})
	}
	return out
}

func instances(in []schema.Instance) []Instance {
	out := make([]Instance, 0, len(in))
	for _, r := range in {
		out = append(out, Instance{ID: r.ID, Kind: r.Kind, Name: r.Name, Scope: r.Scope, Fields: r.Fields})
	}
	return out
}

func relations(in []schema.Relation) []Relation {
	out := make([]Relation, 0, len(in))
	for _, r := range in {
		out = append(out, Relation{From: r.From, To: r.To, Kind: r.Kind, Verb: r.Verb, Class: r.Class, By: Declarer{Resource: r.By.Resource, Field: r.By.Field}})
	}
	return out
}
