// Package client is how other services reach the storage service: its name, its
// protocol, the addresses and versions its answers carry, and the client itself.
package client

import (
	"errors"
	"fmt"
)

var (
	// ErrEmptyIdentity is an empty project, environment, bucket, instance or writer.
	ErrEmptyIdentity = errors.New("storage: an identity segment is empty")

	// ErrNoAddress is an Address or a Bucket that no constructor here made: a zero
	// value, or one assembled by hand. It names nothing.
	ErrNoAddress = errors.New("storage: address was not built by NewAddress")

	// ErrEmptyObjectName is an object named "". S3 has no such object and neither
	// does this: the name is the identity.
	ErrEmptyObjectName = errors.New("storage: object name is empty")

	// ErrNotFound is an object, a version or a row that is not there. A tombstoned
	// object is ErrNotFound too.
	ErrNotFound = errors.New("storage: not found")

	// ErrUnderHeld is a write fewer nodes took than the cloud promises: not refused,
	// not yet safe.
	ErrUnderHeld = errors.New("storage: fewer nodes hold it than the cloud promises")
)

// AssetsBucket is the bucket a project's own assets are kept in, one per
// environment: its builds' logs. Their artifacts are the registry's. A `storage`
// resource's bucket is its id, a CID, so the two never meet.
const AssetsBucket = "assets"

// Bucket is a storage resource in one environment. Only NewBucket builds one; the
// zero Bucket names nothing.
type Bucket struct {
	project     string
	environment string
	name        string
	valid       bool
}

// NewBucket validates. For a shadow environment the caller must pass the parent's
// environment, since a shadow shares its parent's state; the schema does not state
// this.
func NewBucket(project, environment, name string) (Bucket, error) {
	if project == "" || environment == "" || name == "" {
		return Bucket{}, fmt.Errorf("%w: bucket (%q, %q, %q)", ErrEmptyIdentity, project, environment, name)
	}
	return Bucket{project: project, environment: environment, name: name, valid: true}, nil
}

func (b Bucket) Project() string     { return b.project }
func (b Bucket) Environment() string { return b.environment }
func (b Bucket) Name() string        { return b.name }

// Valid reports whether this value came from NewBucket.
func (b Bucket) Valid() bool { return b.valid }

// Instance names one instance of this bucket.
func (b Bucket) Instance(instance string) (Address, error) {
	if !b.Valid() {
		return Address{}, ErrNoAddress
	}
	if instance == "" {
		return Address{}, fmt.Errorf("%w: instance", ErrEmptyIdentity)
	}
	return Address{bucket: b, instance: instance}, nil
}

// Address is one bucket instance. Only NewAddress and Bucket.Instance build one; the
// zero value names nothing.
type Address struct {
	bucket   Bucket
	instance string
}

// NewAddress is the flat door, for a caller holding four wire fields.
func NewAddress(project, environment, bucket, instance string) (Address, error) {
	b, err := NewBucket(project, environment, bucket)
	if err != nil {
		return Address{}, err
	}
	return b.Instance(instance)
}

func (a Address) Bucket() Bucket   { return a.bucket }
func (a Address) Instance() string { return a.instance }

// Valid reports whether this value came from NewAddress or Bucket.Instance.
func (a Address) Valid() bool { return a.bucket.valid && a.instance != "" }

// String is for a log line and an error message.
func (a Address) String() string {
	if !a.Valid() {
		return "storage:<no address>"
	}
	return fmt.Sprintf("%s/%s/%s/%s", a.bucket.project, a.bucket.environment, a.bucket.name, a.instance)
}
