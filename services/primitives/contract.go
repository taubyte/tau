package primitives

import "github.com/taubyte/tau/services/primitives/client"

// The service's contract is declared in its client package; the server names it
// here, the same types and the same sentinels.
type (
	Caches     = client.Caches
	Clocks     = client.Clocks
	Consumers  = client.Consumers
	Delivery   = client.Delivery
	Depth      = client.Depth
	NotLeading = client.NotLeading
	Sending    = client.Sending
)

var (
	ErrNoClock            = client.ErrNoClock
	ErrNoProject          = client.ErrNoProject
	ErrNoEnvironment      = client.ErrNoEnvironment
	ErrNoID               = client.ErrNoID
	ErrNotDeclared        = client.ErrNotDeclared
	ErrNotASync           = client.ErrNotASync
	ErrNotACache          = client.ErrNotACache
	ErrNoEntry            = client.ErrNoEntry
	ErrNoKey              = client.ErrNoKey
	ErrWrongType          = client.ErrWrongType
	ErrTypeUnserved       = client.ErrTypeUnserved
	ErrConsensusUnserved  = client.ErrConsensusUnserved
	ErrInstanceUnserved   = client.ErrInstanceUnserved
	ErrNoInstance         = client.ErrNoInstance
	ErrInstanceUndeclared = client.ErrInstanceUndeclared
	ErrNoItemID           = client.ErrNoItemID
	ErrStartWithRun       = client.ErrStartWithRun
	ErrNoRecordID         = client.ErrNoRecordID
	ErrTooLarge           = client.ErrTooLarge
	ErrBadCursor          = client.ErrBadCursor
	ErrQueueFull          = client.ErrQueueFull
	ErrNoSuchDelivery     = client.ErrNoSuchDelivery
	ErrStaleDelivery      = client.ErrStaleDelivery
	ErrForming            = client.ErrForming
	ErrNoLinks            = client.ErrNoLinks
	ErrClosed             = client.ErrClosed
	ErrNotLeading         = client.ErrNotLeading
	ErrUncertain          = client.ErrUncertain
	ErrLeadMoved          = client.ErrLeadMoved
)
