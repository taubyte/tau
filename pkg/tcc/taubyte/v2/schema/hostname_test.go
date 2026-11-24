package schema_test

import (
	"fmt"
	"strings"
	"testing"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

func TestProjectLabelIsDeterministic(t *testing.T) {
	const id = "09b83a85-a957-8020-b4be-3f4bc085572b"
	assert.Equal(t, schema.ProjectLabel(id), schema.ProjectLabel(id))
	assert.Assert(t, schema.ProjectLabel(id) != schema.ProjectLabel(id+"x"))
}

func TestProjectLabelIsADnsLabel(t *testing.T) {
	label := schema.ProjectLabel("09b83a85-a957-8020-b4be-3f4bc085572b")
	assert.Equal(t, len(label), schema.ProjectLabelLength)
	assert.Equal(t, label, strings.ToLower(label), "case cannot carry information in DNS")
	for _, r := range label {
		ok := (r >= 'a' && r <= 'z') || (r >= '2' && r <= '7')
		assert.Assert(t, ok, "label %q has %q, which base32 does not produce", label, r)
	}
}

func TestProjectLabelDoesNotInheritTheCidPrefix(t *testing.T) {
	a := schema.ProjectLabel("09b83a85-a957-8020-b4be-3f4bc085572b")
	b := schema.ProjectLabel("f850a44f-567f-8e98-9766-c56dd0de7fcc")
	assert.Assert(t, a[:4] != b[:4], "two CIDs sharing a prefix produced labels sharing one: %s %s", a, b)
}

func TestProjectLabelsDoNotCollideAtScale(t *testing.T) {
	const n = 200_000
	seen := make(map[string]string, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("QmTz6X9hTn18fpKxrnbE3BvmkZHy3r1mRyHzfXK3gV%08d", i)
		label := schema.ProjectLabel(id)
		if prev, dup := seen[label]; dup {
			t.Fatalf("collision at %d labels: %q from both %s and %s", len(seen), label, prev, id)
		}
		seen[label] = id
	}
}

func TestGeneratedHost(t *testing.T) {
	const id = "09b83a85-a957-8020-b4be-3f4bc085572b"
	label := schema.ProjectLabel(id)

	assert.Equal(t, schema.GeneratedHost("db", id), "db."+label)
	// the apex of the project's own zone
	assert.Equal(t, schema.GeneratedHost("", id), label)
}

func TestIsGeneratedHostOf(t *testing.T) {
	const id, other = "09b83a85-a957-8020-b4be-3f4bc085572b", "f850a44f-567f-8e98-9766-c56dd0de7fcc"
	label := schema.ProjectLabel(id)

	for _, name := range []string{label, schema.GeneratedHost("db", id), "a-1.b." + label, strings.Repeat("a", 63) + "." + label} {
		assert.Assert(t, schema.IsGeneratedHostOf(name, id), name)
	}
	for _, name := range []string{
		"",
		schema.GeneratedHost("db", other),
		"db" + label,
		"." + label,
		"a.." + label,
		"Db." + label,
		"-a." + label,
		"a-." + label,
		"a_b." + label,
		strings.Repeat("a", 64) + "." + label,
		"api." + label + ".tau.io/x/00000000000000000000." + label,
	} {
		assert.Assert(t, !schema.IsGeneratedHostOf(name, id), name)
	}
}
