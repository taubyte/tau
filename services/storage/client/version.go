package client

import (
	"encoding/base64"
	"fmt"
	"time"
)

// Object is what a put says about its bytes.
type Object struct {
	ContentType string
	// Metadata is the caller's own name/value pairs.
	Metadata map[string]string
	// Versioned is a bucket that keeps every version: this one is kept once a
	// later one supersedes it, rather than collected.
	Versioned bool
	// Expire is how long the version lives, its bucket's lifecycle.expire, kept
	// or not; zero is until it is superseded or deleted.
	Expire time.Duration
	// ID is the put's identity, the caller's: a put repeated under it, while the
	// node that took it remembers it, is that one put rather than another version.
	// Empty is a put no repeat is recognised as.
	ID string
}

// VersionRecord is what one version is: everything a head answers, so resolution
// never fetches a block.
type VersionRecord struct {
	// RootCID is the UnixFS root of the object's bytes. It is an ADDRESS, not
	// a credential — a caller is authorized on the bucket, never on knowing
	// this. It never crosses the RPC boundary to a guest.
	RootCID string

	// Size is the object's byte length, carried so head and the usage sum
	// never touch a block.
	Size uint64

	ContentType string

	// CreatedMS is wall-clock milliseconds, for display only: ordering is the stamp and
	// the grace window is timed from local observation.
	CreatedMS uint64

	// Writer names the node that wrote this version.
	Writer string

	// Tombstone marks this version as a delete. It has a stamp like any other, and a
	// re-create with a later stamp wins over it visibly.
	Tombstone bool

	// Exclusive records that every block of this object was new to this bucket
	// instance when it was imported. It is only ever a HINT THAT SAVES WORK —
	// false means "walk", never "keep".
	Exclusive bool

	// Metadata is the caller's own name/value pairs, carried so head answers
	// them without the bytes.
	Metadata map[string]string

	// Kept is a version its bucket keeps once a later one supersedes it, so its
	// holders never collect it.
	Kept bool

	// ExpiresMS is the wall millisecond the version is gone at, by its bucket's
	// lifecycle.expire, current or not and kept or not; zero is never. Timed on
	// the writer's clock, it is a floor, not a guarantee.
	ExpiresMS uint64
}

// VersionKey is which version: the object, whose write, at what stamp.
type VersionKey struct {
	Address Address
	Name    string
	Stamp   uint64
	Writer  string

	// WriterSegment is the writer as versions are ordered by: ties on a stamp break
	// on it, ascending. It is the writer in unpadded base64url, which is not
	// order-preserving, so ordering by Writer and ordering by WriterSegment are two
	// different orders, and only this one is the one every replica sees.
	WriterSegment string
}

// Version is one version, which it is and what it is.
type Version struct {
	VersionKey
	Record VersionRecord
}

func (v Version) Tombstone() bool { return v.Record.Tombstone }

// NewVersion is the version of name at a written by rec.Writer at stamp.
func NewVersion(a Address, name string, stamp uint64, rec VersionRecord) (Version, error) {
	if !a.Valid() {
		return Version{}, ErrNoAddress
	}
	if name == "" {
		return Version{}, ErrEmptyObjectName
	}
	if rec.Writer == "" {
		return Version{}, fmt.Errorf("%w: writer", ErrEmptyIdentity)
	}
	if len(rec.Metadata) == 0 {
		rec.Metadata = nil
	}
	return Version{
		VersionKey: VersionKey{
			Address:       a,
			Name:          name,
			Stamp:         stamp,
			Writer:        rec.Writer,
			WriterSegment: base64.RawURLEncoding.EncodeToString([]byte(rec.Writer)),
		},
		Record: rec,
	}, nil
}
