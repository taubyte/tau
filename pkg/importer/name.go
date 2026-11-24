package importer

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Source names allow what v2 names do not (`My_API`, `api/users/[id]`); a v2 name is
// one DNS label in lower case, as it is a path segment and a name the cloud spells
// into DNS. A rename is always reported, or edges written against the original names
// point at nothing.

// maxName is a DNS label's length.
const maxName = 63

// Name is s as a v2 name, and whether it had to be changed: lower case, every run of
// anything but a letter or a digit as one '-', none at either end. A name longer than
// a label keeps its start and ends in a hash of the whole, so two long names sharing
// a start stay two.
//
// It is deterministic: the same input is the same name every time, so two runs
// of an import produce the same project and an edge written against one run
// resolves in the next.
func Name(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))

	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}

	out := strings.TrimRight(b.String(), "-")
	if len(out) > maxName {
		sum := sha256.Sum256([]byte(s))
		out = strings.TrimRight(out[:maxName-9], "-") + "-" + hex.EncodeToString(sum[:])[:8]
	}
	if out == "" {
		return "", false
	}
	return out, out != s
}

// Variable is s as an environment variable's name, and whether it had to be changed:
// letters, digits and '_', not starting with a digit. Deterministic, as Name is.
func Variable(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))

	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			// A leading digit is not a name; it is prefixed rather than
			// dropped, because dropping it makes `1api` and `api` the same
			// name and one of them then silently replaces the other.
			if i == 0 {
				b.WriteString("n")
			}
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}

	out := b.String()
	if out == "" {
		return "", false
	}
	return out, out != s
}

// Renamed is the finding a rename produces. It is here so every importer says
// it the same way and a corpus run can count them.
func Renamed(resource, key, from, to string) Finding {
	return Finding{
		Resource: resource,
		Key:      key,
		Level:    Approximated,
		Code:     "NAME_NOT_A_V2_NAME",
		Detail: "\"" + from + "\" is not a name this vocabulary accepts and was imported as \"" + to +
			"\"; anything outside this config that refers to it by the old name — a dashboard, a runbook, a script — still says the old one",
	}
}
