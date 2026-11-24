package importer_test

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/importer"
)

func TestASourceNameBecomesAV2Name(t *testing.T) {
	type testCase struct {
		in      string
		want    string
		renamed bool
	}
	for _, c := range []testCase{
		{"api", "api", false},
		{"my-api", "my-api", false},
		{"api2", "api2", false},
		{"1api", "1api", false},

		{"my_api", "my-api", true},
		{"_internal", "internal", true},
		{"web--1", "web-1", true},
		{"api/users/[id]", "api-users-id", true},
		{"api.heavy.ts", "api-heavy-ts", true},
		{"UPPER-case", "upper-case", true},

		// A NAME LONGER THAN A LABEL ENDS IN A HASH OF THE WHOLE, so two that share
		// their first 54 characters stay two.
		{strings.Repeat("a", 70), strings.Repeat("a", 54) + "-" + hashOf(strings.Repeat("a", 70)), true},

		{"", "", false},
	} {
		got, renamed := importer.Name(c.in)
		require.Equal(t, c.want, got, c.in)
		require.Equal(t, c.renamed, renamed, c.in)
	}
}

func TestNameIsDeterministic(t *testing.T) {
	for range 10 {
		got, _ := importer.Name("my-api.v2")
		require.Equal(t, "my-api-v2", got)
	}
}

func TestRenamingSaysWhatChanged(t *testing.T) {
	f := importer.Renamed("my-api", "services", "My_API", "my-api")

	require.Equal(t, importer.Approximated, f.Level)
	require.Equal(t, "NAME_NOT_A_V2_NAME", f.Code)
	require.Equal(t, "my-api", f.Resource)
	require.Equal(t, "services", f.Key)
	require.Contains(t, f.Detail, `"My_API"`)
	require.Contains(t, f.Detail, `"my-api"`)
	require.Contains(t, f.Detail, "runbook",
		"the cost of a rename is everything outside this config that still says the old name")
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:8]
}

func TestALongNameIsOneLabel(t *testing.T) {
	a, _ := importer.Name(strings.Repeat("x", 54) + "-first-of-two")
	b, _ := importer.Name(strings.Repeat("x", 54) + "-second-of-two")
	require.NotEqual(t, a, b)
	require.Len(t, a, 63)
}

func TestAnEnvironmentVariableKeepsItsOwnRule(t *testing.T) {
	type testCase struct {
		in, want string
		renamed  bool
	}
	for _, c := range []testCase{
		{"DATABASE_URL", "DATABASE_URL", false},
		{"_internal", "_internal", false},
		{"log-level", "log_level", true},
		{"1st", "n1st", true},
		{"", "", false},
	} {
		got, renamed := importer.Variable(c.in)
		require.Equal(t, c.want, got, c.in)
		require.Equal(t, c.renamed, renamed, c.in)
	}
}
