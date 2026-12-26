// Package jobs is build's private side: the queue (raft), the jobs (events in
// kvdb, events.go), and each claimed job handed to a builder that opened a stream
// to the leader (dispatch.go), served as plm.proto's QueueService, JobService
// and BuilderService to other tau nodes over p2p/rpc and reachable no other way.
// The public side, taking webhooks off the internet, is services/plm/ingress.
//
// Five rules:
//
//  1. Every RPC is leader-only, reads included; a follower answers
//     CodeUnavailable (leader.go). No forwarding, no leader cache, no staleness.
//  2. Ack is the commit point. A run's terminal event is written only after the
//     queue accepted the ack, the one compare-and-swap here: the loser of a
//     leadership flap gets ErrStaleDelivery and settles nothing.
//  3. The claim's deadline bounds the run (less a margin, capped by
//     BuildTimeout); a run outliving its claim is a second claimer.
//  4. Cancel is an event, and a job's read and the entry it decides are one
//     section (section.go's jobLock), so Cancel and Retry on rpc goroutines
//     cannot interleave with the claim loop. Across nodes nothing is locked: the
//     fold (events.go) gives every node the same job from the same events.
//  5. A claimed job is cancelled only once its run's builder has stopped the
//     run, and that builder refuses while the run is in a critical zone or has
//     ended: a cancelled job never runs what its build published.
//
// A section's write is made while the deciding read's section is still held
// (runtime: a handle dies when withJob returns), by the body that took that read
// (compiler: every write is a method on the handle), and only about the job the
// read was on (compiler for the subject; for events.go's key grammar, the
// censuses in population_test.go).
//
// New binds no port and opens nothing; it takes a host, the queue's raft store
// (pkg/queue's Store), the kvdb database the jobs live in, the builders it hands runs
// to, and one question for auth. What a job builds is run and stored by a builder
// (services/builder), over the builder's own protocol, which answers with the cids.
//
// A push is a plan job: the builder reads which environments the commit feeds, and
// each becomes a job of its own (id over repository, ref, commit, environment),
// since a build can depend on its environment. A plan keeps no log; what it said
// opens each environment job's.
//
// A log lives on its builder, and only its cid is replicated: while the build runs it
// is an append-only file the builder owns (services/builder/livelog); a follower reads
// it at an offset through any plm node, which proxies to the builder the record
// names; when the job is settled plm has the builder seal it, which compresses it
// into the logs instance of its environment's assets bucket, and its cid lands on
// the record, only if the whole log was stored. An artifact is kept by the registry
// under the project, the environment and the resource it was built for and the
// commit it was built from, and a run's last
// task, at its builder, publishes a revision of its environment pinning that commit
// for each resource it built, before its job settles; a worker names the artifact
// from the revision it holds and asks the registry where it is. plm never writes to
// manifests: it takes the internet's pushes, so what a cloud runs is never its to
// change.
//
// Known gaps: a record's identity fields other than ID are whatever the body
// hands over; a log can reach the asset store with no cid reaching any job if
// leadership is lost after the builder seals it (bounded by PublishTimeout; the job
// is rebuilt); nothing bounds how much a build stores; and a run that published
// whose plm node died before settling it leaves its job claimed, so a cancel after
// its builder let the log go records Cancelled over what runs. A finished job is
// erased after JobRetention, whether or not what it built still runs.
package jobs
