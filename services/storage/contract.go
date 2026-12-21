package storage

import "github.com/taubyte/tau/services/storage/client"

// The service's contract is declared in its client package; the server names it
// here, the same types and the same sentinels.
type (
	Address       = client.Address
	Bucket        = client.Bucket
	Object        = client.Object
	Store         = client.Store
	Version       = client.Version
	VersionKey    = client.VersionKey
	VersionRecord = client.VersionRecord
)

var (
	ErrEmptyIdentity   = client.ErrEmptyIdentity
	ErrNoAddress       = client.ErrNoAddress
	ErrEmptyObjectName = client.ErrEmptyObjectName
	ErrNotFound        = client.ErrNotFound
	ErrUnderHeld       = client.ErrUnderHeld
)
