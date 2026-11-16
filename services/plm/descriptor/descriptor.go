// Package descriptor holds what plm and the builder both need: the protocol id each serves
// and the service descriptors. The two sit on either side of a trust boundary:
// plm takes webhooks and the job API off the internet and holds the queue and the
// job records, but no clone credentials and no runtime; a builder clones, runs a
// repository's code and publishes what it built, and is reached over p2p alone, by
// plm handing it a run. It imports p2p/rpc and the generated code only, never
// pkg/http.
package descriptor

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1/builderv1connect"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
)

// Protocol is "/tau/plm/v1", derived from the schema. Every service block of
// plm.proto mounts behind it.
var Protocol = rpc.Protocol(plmv1connect.QueueServiceName)

// BuilderProtocol is "/tau/builder/v1", what a builder serves.
var BuilderProtocol = rpc.Protocol(builderv1connect.BuilderServiceName)

// DefaultEligibleRefs is the refs a cloud builds unless plm's section names
// others, read by its queue and by its routes alike. Restated rather than
// imported from v1's frozen specs.
func DefaultEligibleRefs() []string { return []string{"refs/heads/main", "refs/heads/master"} }

// QueueDomain names the consistency domain plm's queue lives in, fixed by
// plm.proto. Exported so the composer knows which domain to open.
const QueueDomain = "plm/queue"

// PLM is the public service: forges and people reach it over HTTP, and it holds
// the queue and the job records, serving plm.proto behind Protocol to the other
// plm nodes.
// It is never part of running everything, and its queue is a raft group cm's
// settings time.
var PLM = service.Descriptor{Name: service.PLM, Protocol: Protocol, Public: true, OnlyNamed: true}

// Builder is the private service that runs builds, serving builder.proto behind
// BuilderProtocol over p2p and facing nothing else.
var Builder = service.Descriptor{Name: service.Builder, Protocol: BuilderProtocol}
