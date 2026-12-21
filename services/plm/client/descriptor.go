package client

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
)

// Protocol is "/tau/plm/v1", derived from the schema. Every service block of
// plm.proto mounts behind it.
var Protocol = rpc.Protocol(plmv1connect.QueueServiceName)

// DefaultEligibleRefs is the refs a cloud builds unless plm's section names
// others, read by its queue and by its routes alike. Restated rather than
// imported from v1's frozen specs.
func DefaultEligibleRefs() []string { return []string{"refs/heads/main", "refs/heads/master"} }

// QueueDomain names the consistency domain plm's queue lives in, fixed by
// plm.proto. Exported so the composer knows which domain to open.
const QueueDomain = "plm/queue"

// Descriptor is the public service: forges and people reach it over HTTP, and it
// holds the queue and the job records, serving plm.proto behind Protocol to the
// other plm nodes. It is never part of running everything, and its queue is a raft
// group cm's settings time.
var Descriptor = service.Descriptor{Name: service.PLM, Protocol: Protocol, Public: true, OnlyNamed: true}
