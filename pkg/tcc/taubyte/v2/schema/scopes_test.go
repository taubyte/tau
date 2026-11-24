package schema_test

import (
	"testing"

	"gotest.tools/v3/assert"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

func TestAnAccessEntryIsNotReportedAsAScope(t *testing.T) {
	const (
		workflowID = "bbe5f975-c1dd-86e1-bf62-5efb3a191c82"
		queueID    = "336359d4-6928-8b65-a2b4-060160f31c5d"
	)

	obj := map[string]any{
		"object": map[string]any{
			"id": "09b83a85-a957-8020-b4be-3f4bc085572b", "name": "shop",
			"workflow": map[string]any{
				workflowID: map[string]any{
					"name": "checkout",
					// what the lowering produced: keyed by id, genuinely held.
					"sync": map[string]any{queueID: map[string]any{"name": "checkout-reserve", "type": "queue"}},
					// what the resource declares for itself: keyed by the
					// author's label, and naming a kind that IS a scope.
					"agent": map[string]any{"helper": map[string]any{
						"name": "support", "ops": []any{"invoke"},
					}},
				},
			},
		},
	}

	var scopes []string
	for _, s := range schema.Scopes(obj) {
		scopes = append(scopes, s.Kind+"/"+s.Name)
	}
	assert.DeepEqual(t, scopes, []string{"workflow/checkout"})

	kinds := schema.ScopeKinds(obj)
	assert.Equal(t, kinds["checkout"], "workflow")
	_, invented := kinds["checkout/support"]
	assert.Assert(t, !invented,
		"an agent this workflow REACHES was reported as an agent it CONTAINS: %v", kinds)
}
