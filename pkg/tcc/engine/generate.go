package engine

import (
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Generated fields are values a consumer mints rather than asks for, such as a
// resource id; the DSL names the generator so consumers agree.

// Known generator ids. A generated field names one of these; a consumer that
// doesn't recognize the id treats the field as read-only and leaves it alone.
const (
	// DeriveResourceID is the id of a resource nobody authored: what a lowering
	// produces. Same inputs, same id, forever — see derivedUUID.
	DeriveResourceID = "resource-id"

	// GenUUID mints a fresh UUID, version 7: unique per call, and sorting by when it
	// was minted.
	GenUUID = "uuid"
)

// Generated declares that this attribute's value is minted by a known generator
// rather than authored — a UI renders it read-only and fills it via Generate.
// Schema/tooling only: no compile, parse or validation effect (the field keeps
// whatever validator it declares).
func Generated(kind string) Option { return Annotate("generated", kind) }

// Given declares an attribute the compile is given, under key in its environment,
// rather than one a document holds: the driver writes it into the compiled object,
// refuses a document that sets it, and fails a compile given none.
func Given(key string) Option { return Annotate("given", key) }

// GivenAs is the environment key an attribute is given under, or "" for one a
// document holds.
func GivenAs(a *Attribute) string {
	if a == nil {
		return ""
	}
	key, _ := a.Meta["given"].(string)
	return key
}

// GeneratorOf is the generator a declares, "" for an authored attribute.
func GeneratorOf(a *Attribute) string {
	kind, _ := Annotation[string](a, "generated")
	return kind
}

// GeneratedBy reports the generator declared for a field of a group, or "" when
// authored. The root's own fields are asked for through RootDocument.
func GeneratedBy(root []*Node, group string, field []string) string {
	a := findAttr(root, group, field)
	if a == nil {
		return ""
	}
	return GeneratorOf(a)
}

// Generate mints a value for a generated field. seed is the caller's context
// (e.g. the resource's address); a generator MUST mix in its own entropy rather
// than rely on it, so two resources that share a seed still never collide and
// re-generating one never reproduces the old value.
func Generate(kind string, seed ...any) (string, error) {
	switch kind {
	case GenUUID:
		id, err := uuid.NewV7()
		if err != nil {
			return "", fmt.Errorf("minting a uuid: %w", err)
		}
		return id.String(), nil
	case "":
		return "", errors.New("not a generated field")
	}
	return "", fmt.Errorf("unknown generator %q", kind)
}

// Derived fields are a pure function of the document; Generated ones mint fresh
// entropy. A minted id that reproduced would collide, and a derived name that
// did not would resolve differently in two consumers.

const (
	// DeriveDNSLabel turns an identifier into one DNS label: sha2-256, base32, 13
	// characters. See dnsLabel for why base32 and why 13.
	DeriveDNSLabel = "dns-label"
)

// Derived declares that an attribute's value is computed from the named sibling
// fields rather than authored — a UI renders it read-only and fills it via Derive.
// Schema/tooling only: no compile, parse or validation effect.
func Derived(kind string, from ...string) Option {
	return func(a *Attribute) {
		Annotate("derived", kind)(a)
		Annotate("derivedFrom", from)(a)
	}
}

// Derive computes a derived field from its inputs. Unlike Generate it takes no
// entropy and returns the same value for the same inputs, on every machine, forever.
func Derive(kind string, from ...string) (string, error) {
	switch kind {
	case DeriveDNSLabel:
		return dnsLabel(from...)
	case DeriveResourceID:
		return derivedUUID(from...)
	case "":
		return "", errors.New("not a derived field")
	}
	return "", fmt.Errorf("unknown derivation %q", kind)
}

// dnsLabelLength is set by the birthday bound, not by how many identifiers there are today.
// With N identifiers in a space of S the chance of any collision is about N²/2S:
//
//	 8 chars = 40 bits = 1.1e12    at 1M: ~1 in 2        — unusable
//	10 chars = 50 bits = 1.1e15    at 1M: ~1 in 2,200
//	13 chars = 65 bits = 3.7e19    at 1M: ~1 in 74,000,000
//
// 13 leaves room for two orders of magnitude past "millions" and spends 13 of the 63
// characters a DNS label allows, which nothing else is competing for.
const dnsLabelLength = 13

// Base32, not base62: DNS labels are case-insensitive (RFC 4343), so a
// case-spending alphabet collides invisibly.
var dnsLabelEncoding = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// The input is HASHED rather than re-encoded. A UUID v7's leading bytes are the time
// it was minted, shared by every id minted that millisecond, so a prefix of one is
// nearly a constant. Hashing is what makes every character carry entropy.
func dnsLabel(from ...string) (string, error) {
	if len(from) == 0 || from[0] == "" {
		return "", errors.New("dns-label needs an identifier to derive from")
	}
	sum := sha256.Sum256([]byte(strings.Join(from, "\x00")))
	return dnsLabelEncoding.EncodeToString(sum[:])[:dnsLabelLength], nil
}

// resourceSpace is the namespace derived resource ids are hashed in. Part of what a
// derived id is: changing it changes every compiler-written resource's id.
var resourceSpace = uuid.MustParse("6f1b8a52-3c2e-4d9a-9e57-0a4c7d1b2e63")

// derivedUUID is GenUUID without the randomness: a compiler-written resource must
// keep its id across compiles, so it is a pure function of the source resource's
// id, the kind and the part: a UUID version 8 over their sha2-256.
func derivedUUID(from ...string) (string, error) {
	if len(from) == 0 {
		return "", errors.New("a derived id needs something to derive from")
	}
	// NUL-joined: two different splits of the same characters must not collide, which
	// concatenation alone would allow (a+bc == ab+c).
	return uuid.NewHash(sha256.New(), resourceSpace, []byte(strings.Join(from, "\x00")), 8).String(), nil
}
