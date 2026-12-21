package storage

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	ds "github.com/ipfs/go-datastore"

	"github.com/taubyte/tau/services/storage/client"
)

// The key layout, and the only file in this package that builds a replicated key:
//
//	/b/<proj>/<env>/<bkt>/<inst>/o/<hexname>/<^stamp:016x>/<writer>  version row
//	/b/<proj>/<env>/<bkt>/<inst>/u/<writer>/added                    uint64
//	/b/<proj>/<env>/<bkt>/<inst>/u/<writer>/removed                  uint64
//	/b/<proj>/<env>/<bkt>/<inst>/u/<writer>/checkpoint               uint64
//	/b/<proj>/<env>/<bkt>/i/<inst>                                   admission row
//
// Identities are unpadded base64url, so each is one segment that is never "." or
// ".." and never merges with a neighbour. An encoded identity is at least two
// characters, so the one-letter literals are unreachable from one.
//
// Object names are caller-controlled bytes and do not survive go-datastore's
// cleaning raw:
//
//	"a"                -> /b/P/E/B/I/o/a          )  TWO NAMES, ONE KEY
//	"a/"               -> /b/P/E/B/I/o/a          )
//	"a//b"             -> /b/P/E/B/I/o/a/b        )  TWO NAMES, ONE KEY
//	"a/./b"            -> /b/P/E/B/I/o/a/b        )
//	"a/../b"           -> /b/P/E/B/I/o/b
//	".."               -> /b/P/E/B/I              THE /o/ PREFIX IS GONE
//	"../../etc/passwd" -> /b/P/E/B/etc/passwd     AND SO IS THE INSTANCE
//
// Hex makes any name one segment, preserves order and prefixes (base64url does not),
// and every hex digit sorts above the "/" in kvdb's "<key>/v" physical layout, so a
// prefix name cannot sort after its extension. It doubles key length.
//
// The stamp is complemented so byte order is newest-first, and zero-padded since
// byte order is the only sort. There is no bucket meta key: a bucket's shape comes
// from the compiled config.

const (
	// bucketsRoot is where every replicated row in this service lives.
	bucketsRoot = "/b"

	// objectsSegment holds a bucket instance's version rows.
	objectsSegment = "o"
	// usageSegment holds a bucket instance's per-writer accounting rows.
	usageSegment = "u"
	// instancesSegment holds a BUCKET's admission rows — one per instance,
	// under the bucket rather than under an instance, because instances.limit
	// counts the instances a bucket holds and a row keyed by the instance it
	// is filed under cannot be counted.
	instancesSegment = "i"

	usageAdded      = "added"
	usageRemoved    = "removed"
	usageCheckpoint = "checkpoint"

	// stampWidth is the fixed width of the complemented stamp segment: a
	// uint64 in hex is always sixteen digits.
	stampWidth = 16
)

// segment encodes an identity into exactly one path segment: unpadded
// base64url (RFC 4648 §5), whose alphabet is A-Za-z0-9-_. The encoding of ANY
// string is one segment, cannot be "." or "..", and cannot move a boundary —
// which is why nothing here has to care that go-datastore cleans keys.
func segment(id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id))
}

// unsegment reverses segment. It fails on a segment this package did not
// write.
func unsegment(s string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", fmt.Errorf("%w: segment %q: %w", ErrNotThisServicesRow, s, err)
	}
	return string(raw), nil
}

// objectSegment encodes an object name into exactly one hex path segment.
func objectSegment(name string) (string, error) {
	if name == "" {
		return "", ErrEmptyObjectName
	}
	return hex.EncodeToString([]byte(name)), nil
}

// objectName reverses objectSegment.
func objectName(seg string) (string, error) {
	raw, err := hex.DecodeString(seg)
	if err != nil {
		return "", fmt.Errorf("%w: object segment %q: %w", ErrNotThisServicesRow, seg, err)
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("%w: empty object segment", ErrNotThisServicesRow)
	}
	return string(raw), nil
}

// namePrefixSegment encodes a LIST prefix. It differs from objectSegment in
// exactly one way: the empty prefix is legal and means "every object", where
// the empty NAME is not an object at all.
//
// The result is a RAW BYTE PREFIX of the encoded name, not a namespace: hex is
// fixed width, so hex(p) prefixes hex(n) exactly when p prefixes n. A caller
// must therefore match it with a byte-prefix filter and never with
// query.Query.Prefix, which appends "/" and only matches whole segments.
func namePrefixSegment(prefix string) string {
	return hex.EncodeToString([]byte(prefix))
}

// stampSegment is the complemented, zero-padded stamp: the segment that makes
// byte order newest-first.
func stampSegment(stamp uint64) string {
	return fmt.Sprintf("%0*x", stampWidth, ^stamp)
}

// stampFromSegment reverses stampSegment. It insists on the fixed width,
// because an unpadded stamp would sort wrong and a row carrying one was not
// written by this service.
func stampFromSegment(s string) (uint64, error) {
	if len(s) != stampWidth {
		return 0, fmt.Errorf("%w: stamp segment %q is %d characters, not %d", ErrNotThisServicesRow, s, len(s), stampWidth)
	}
	v, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: stamp segment %q: %w", ErrNotThisServicesRow, s, err)
	}
	return ^v, nil
}

// bucketKey is a bucket's own key prefix: shard.go hashes it. The zero Bucket has
// none.
func bucketKey(b Bucket) string {
	if !b.Valid() {
		return ""
	}
	return strings.Join([]string{bucketsRoot, segment(b.Project()), segment(b.Environment()), segment(b.Name())}, "/")
}

// addressKey is a bucket instance's key prefix, the root of an object key.
func addressKey(a Address) (string, error) {
	if !a.Valid() {
		return "", ErrNoAddress
	}
	return bucketKey(a.Bucket()) + "/" + segment(a.Instance()), nil
}

// instancesPrefix is where a bucket's admission rows live. It ends in "/" so a
// prefix scan cannot reach a sibling whose encoded name merely starts the same
// way.
func instancesPrefix(b Bucket) (string, error) {
	if !b.Valid() {
		return "", ErrNoAddress
	}
	return bucketKey(b) + "/" + instancesSegment + "/", nil
}

// admissionKey is the row recording that one instance was admitted. It is
// keyed under the BUCKET so the rows can be counted against instances.limit.
func admissionKey(b Bucket, instance string) (string, error) {
	prefix, err := instancesPrefix(b)
	if err != nil {
		return "", err
	}
	if instance == "" {
		return "", fmt.Errorf("%w: instance", ErrEmptyIdentity)
	}
	return prefix + segment(instance), nil
}

// instanceFromAdmissionKey inverts admissionKey.
func instanceFromAdmissionKey(b Bucket, key string) (string, error) {
	prefix, err := instancesPrefix(b)
	if err != nil {
		return "", err
	}
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok || rest == "" || strings.Contains(rest, "/") {
		return "", fmt.Errorf("%w: %q is not an admission row of %s", ErrNotThisServicesRow, key, b.Name())
	}
	return unsegment(rest)
}

// objectsPrefix is the namespace holding every version row of this instance.
// It is a WHOLE-SEGMENT namespace, so it is the value to pass as a datastore
// query prefix.
func objectsPrefix(a Address) (string, error) {
	root, err := addressKey(a)
	if err != nil {
		return "", err
	}
	return root + "/" + objectsSegment, nil
}

// objectPrefix is the namespace holding every version of ONE object. It is
// also a whole-segment namespace — the object name is exactly one segment —
// which is what makes "the current version" a query with a limit of one
// against a physically scoped scan.
func objectPrefix(a Address, name string) (string, error) {
	root, err := objectsPrefix(a)
	if err != nil {
		return "", err
	}
	seg, err := objectSegment(name)
	if err != nil {
		return "", err
	}
	return root + "/" + seg, nil
}

// listPrefix is the raw byte prefix selecting every object whose name begins with
// namePrefix; the empty prefix selects the whole instance. Filter with it, never pass
// it as query.Query.Prefix (which matches whole segments only).
func listPrefix(a Address, namePrefix string) (string, error) {
	root, err := objectsPrefix(a)
	if err != nil {
		return "", err
	}
	return root + "/" + namePrefixSegment(namePrefix), nil
}

// versionKey is the row one write produces. The writer is in the key, so two nodes
// writing one object at one stamp write two different keys.
func versionKey(a Address, name string, stamp uint64, writer string) (string, error) {
	prefix, err := objectPrefix(a, name)
	if err != nil {
		return "", err
	}
	if writer == "" {
		return "", fmt.Errorf("%w: writer", ErrEmptyIdentity)
	}
	return prefix + "/" + stampSegment(stamp) + "/" + segment(writer), nil
}

// usageKey builds one of the three per-writer accounting rows. Each has
// exactly one writer — the peer named in the key — so a read-modify-write on
// it is AGENTS-legal, which is the only reason a counter is allowed to exist
// in a CRDT at all.
func usageKey(a Address, writer, kind string) (string, error) {
	root, err := addressKey(a)
	if err != nil {
		return "", err
	}
	if writer == "" {
		return "", fmt.Errorf("%w: writer", ErrEmptyIdentity)
	}
	switch kind {
	case usageAdded, usageRemoved, usageCheckpoint:
	default:
		return "", fmt.Errorf("%w: usage row kind %q", ErrNotThisServicesRow, kind)
	}
	return root + "/" + usageSegment + "/" + segment(writer) + "/" + kind, nil
}

// usagePrefix is the namespace holding every writer's accounting rows for this
// instance: what a usage sum scans.
func usagePrefix(a Address) (string, error) {
	root, err := addressKey(a)
	if err != nil {
		return "", err
	}
	return root + "/" + usageSegment, nil
}

// ParseVersionKey inverts versionKey. Parsing exists because a scan returns keys
// and the answer — which object, whose write, at what stamp — is entirely in the
// key. The value is never needed to order two rows. Every part is checked: a key with the
// wrong depth, a segment that is not base64url, a name that is not hex, a
// stamp that is not sixteen hex digits — each is a row this service did not
// write, and each is an error rather than a value quietly skipped.
func ParseVersionKey(key string) (VersionKey, error) {
	parts := strings.Split(strings.TrimPrefix(key, "/"), "/")
	// b / proj / env / bkt / inst / o / name / stamp / writer
	const want = 9
	if len(parts) != want || "/"+parts[0] != bucketsRoot || parts[5] != objectsSegment {
		return VersionKey{}, fmt.Errorf("%w: %q is not a version row", ErrNotThisServicesRow, key)
	}

	project, err := unsegment(parts[1])
	if err != nil {
		return VersionKey{}, err
	}
	environment, err := unsegment(parts[2])
	if err != nil {
		return VersionKey{}, err
	}
	bucket, err := unsegment(parts[3])
	if err != nil {
		return VersionKey{}, err
	}
	instance, err := unsegment(parts[4])
	if err != nil {
		return VersionKey{}, err
	}
	name, err := objectName(parts[6])
	if err != nil {
		return VersionKey{}, err
	}
	stamp, err := stampFromSegment(parts[7])
	if err != nil {
		return VersionKey{}, err
	}
	writer, err := unsegment(parts[8])
	if err != nil {
		return VersionKey{}, err
	}

	addr, err := client.NewAddress(project, environment, bucket, instance)
	if err != nil {
		return VersionKey{}, fmt.Errorf("%w: %q: %w", ErrNotThisServicesRow, key, err)
	}
	return VersionKey{
		Address:       addr,
		Name:          name,
		Stamp:         stamp,
		Writer:        writer,
		WriterSegment: parts[8],
	}, nil
}

// clean reports whether a key survives go-datastore's cleaning unchanged. It
// is the property every builder above is written to satisfy, and store_test.go
// drives it over generated identities and object names rather than over a list
// somebody thought of.
func clean(key string) bool { return ds.NewKey(key).String() == key }
