# AGENTS.md

Working notes for anyone — human or agent — changing this codebase. Rules here exist
because getting them wrong produced a real bug, not because they sound tidy.

## Designing around kvdb

`core/kvdb` is a **CRDT key-value store** (go-ds-crdt), not a database. It replicates
between nodes and merges concurrent writes with **last-write-wins per key**. There are no
transactions, no compare-and-swap, and no cross-key atomicity. Design for that or lose
data.

### 1. One key per entry. Never a contended key.

The single most important rule. If two nodes can write the same key with different
content, one write is silently discarded.

```
BAD   /lookup/org/{provider}/{owner}          → account_id
GOOD  /lookup/org/{provider}/{owner}/{account_id} → linked-at
```

In the bad layout two nodes claiming the same namespace both write one key and LWW picks a
winner — the loser vanishes with no error. In the good layout they write **different**
keys, so nothing is lost.

Same rule kills read-modify-write on a collection. Never store a CBOR slice or map that
callers append to: reader A and reader B both read `[x]`, write `[x,y]` and `[x,z]`, and
one entry disappears. Split the collection into one key per element.

### 2. Put the discriminator in the key path.

If an entry belongs to a `(provider, owner, account)` tuple, all three go in the path. Any
part you leave out of the key is a part two writers can collide on.

Corollary: keys are also your index. `List(ctx, prefix)` is the only query mechanism, so
lay paths out so the prefix scans you need are cheap and the ones you don't need are
impossible.

### 3. Make conflict visible, then resolve it deterministically.

Rule 1 means a genuine conflict — two accounts legitimately claiming one namespace — shows
up as two entries rather than one silently winning. That is the point. Do not try to
prevent it with a lock you do not have; resolve it on read:

- scan the prefix
- order by a stable value carried **in the entry** (a timestamp), with a second key
  (the id) breaking ties for a total order
- take the first

Every node then computes the same answer from the same replicated state, with no
coordination and no dependence on write ordering or clock skew between nodes mattering to
correctness.

### 4. Read-then-write guards are UX, not correctness.

Checking "is this already claimed?" before writing is worth doing — it gives a clear error
in the overwhelmingly common uncontended case. It guarantees nothing under concurrency,
because another node can write between your read and your write. Never let correctness
depend on one. Rule 3 is what makes the outcome safe.

### 5. Deletes are writes too.

A delete is LWW against a concurrent write to the same key. A delete racing a re-create can
lose. If ordering matters, carry it in the value and resolve on read.

### 6. Only subscribed instances replicate.

A kvdb replicates to instances that are **open and subscribed**. A write acknowledged by a
single node can die with that node if no other holder had the database open. Anything doing
load/unload must keep claimants co-loaded during active writes and barrier on acknowledgement
from more than one holder. See `pkg/kvdb`.

### 7. Byte order is your only sort order.

`List` returns keys in byte order. To scan chronologically, zero-pad the numeric segment to
fixed width so lexicographic order matches numeric order — `pkg/raft/storage.go:40` and
`pkg/raft/queue.go:60` pad indices to 20 digits for this reason. Unpadded numbers sort
`1, 10, 2`.

### 8. Key naming: path segments, not compound words.

Use `/lookup/account/slug/{slug}`, not `/lookup/account_slug/{slug}`. Segments are what the
prefix scanner understands; an underscore is invisible to it and forecloses scanning the
intermediate level later.

### 9. Normalise before keying.

Anything case-insensitive in the real world (email, provider namespaces) must be
canonicalised before it becomes part of a key, or `Acme` and `acme` become two entries for
one thing and every uniqueness property built on that key quietly fails. The store
lowercases emails in several places; do the same for any new identifier.

### Checklist

- [ ] Can two nodes write this exact key with different content? If yes, redesign.
- [ ] Am I appending to a stored collection? If yes, split it into keys.
- [ ] Is every part of the entry's identity in the key path?
- [ ] If a conflict happens anyway, does every node resolve it the same way?
- [ ] Does correctness rest on a read-then-write guard? It must not.
- [ ] Are numeric key segments zero-padded to fixed width?
- [ ] Are case-insensitive identifiers normalised before keying?

## Every resource kind gets a test project

A test project per resource kind, and projects that **combine** kinds, is how the
logic gets validated and how the v2 schema gets refined. Both halves matter, and the
second is the one that is easy to skip.

`instance/dream/projects/` is the **only** thing in this repo that runs a declaration all
the way through: yaml → tcc → compile → publish → resolve → grant. A test that builds
a compiled object in Go and publishes that has skipped every step where the schema has
an opinion.

### A kind is not proven until a project shows it

A passing test that assembles its own compiled object proves that object works. It says
nothing about the kind as an author declares it, because the declaration never ran. Do
not describe such a kind as working, done, or covered — describe it as having a test
that does not exercise the declared path. The distinction is the whole point of this
rule, and it is easy to lose in a status table.

### Why this is a rule and not a preference

`instance/dream/queue_test.go` used to hand-build its compiled object. Converting it to a
real corpus project showed the fixture had been describing **a different deployment
than the one under test**:

- the dead-letter queue was missing `max_attempts` and `visibility_timeout` entirely —
  the compiler materialises them from `DefaultWhen("type","queue")`, so the runtime
  always had them and the fixture under-stated the queue it claimed to test;
- `implements` was empty, where the vocabulary defaults it to `handler` and
  `services/worker/engine/worker_test.go` asserts exactly that.

Neither was visible from the Go side. Both fell out of compiling the yaml once.

### Negative projects, too

A project that must **fail** to compile is the only way a missing check surfaces. Two
validators were named in the schema's own comments as enforcing sync constraints and were
**defined nowhere** — `checkSyncOps` and `checkDeadLetterIsAQueue`. `ops: [append]` on a
queue compiled clean, and so did a `dead_letter` pointing at a log. Nothing noticed,
because nothing ever asked the compiler to refuse. Both are checks declared on `sync`
now (`typedOps`, `deadLetterIsAQueue`), each with a project under `refused/sync/`.

### Combinations are where the references live

A single-kind project tests the kind. A project combining kinds tests what sits
*between* them — Refs, namespaces, scoping. `dead_letter` is `Ref("sync")`, and the
schema comment says why the check cannot live on the Ref: *"a Ref cannot say 'a sync of
type queue'"*. That constraint can only be enforced across resources, which is what a
check declared on the kind is: `interp.Checks`, run over the compiled object with the
instances and the references the compile resolved.

### Only for kinds that are actually implemented

A project for a kind whose runtime is half-built tests nothing and fails for reasons
that teach nothing. Write projects for kinds that are finished; for the rest, the
project is part of finishing them.

### Checklist

- [ ] Does this kind have a project under `instance/dream/projects/`?
- [ ] Does the test DEPLOY that project, rather than publish a Go literal?
- [ ] Is there a project combining this kind with the kinds it references?
- [ ] Is there a project that must be REFUSED, covering each constraint the schema
      claims to enforce?
- [ ] Is every resource id a UUID in its one spelling, lower case with hyphens, and
      its resource's own within the project? The compile refuses one two resources
      share, naming both. `project.yaml` carries no id: the cloud issues a project's
      when it is created or imported, and the compile is given it.
- [ ] If the compiled object differs from what you expected, is the COMPILER wrong, or
      were you? It is usually you.

## Services reach each other over the network

A service reaches another only through that service's client, which finds it with
libp2p discovery. Never through a Go handle to it (`service.Local` or `service.Get` of
another service), even when both run on one node: a node reaching itself is the
transport's business (`rpc.Self`), not the service's. Nothing places a service beside
another, and any start order converges.

### Why this is a rule and not a preference

Tests ran every service on one node, so a service that only worked beside another
looked fine until a cloud spread them out. dns that needed a stats view on its own
node, storage that never listened on a node without cm, and a gateway that served no
package files without a worker beside it all passed their tests. `scripts/locality_test.go`
lists every same-node lookup still left, each with why; a new one fails it.

### Checklist

- [ ] Does this service reach another only through its client, over discovery?
- [ ] Does `Start` wait on no other service? What it needs to boot it gets through a
      client in the background, listening once it has it; what it needs only for a
      request makes that request fail while the other is out of reach.
- [ ] Do the tests run each mock as a listening service found over the network,
      rather than handing it in with an option?
- [ ] Does the test still pass with each service on a node of its own?

## Keep the garbage collector's work small

The goal is as little GC work as possible. New code follows these rules; a whole-codebase
audit comes later.

### 1. Find the allocations before changing code.

Profile first. A heap profile separates allocation volume (`alloc_space`) from retained
memory (`inuse_space`); churn is the first, a leak the second. `go build -gcflags=-m` says
why a value escapes to the heap. See the [GC guide](https://go.dev/doc/gc-guide).

### 2. Reuse temporary storage.

`sync.Pool` cuts allocation churn for short-lived buffers, but the runtime may drop its
entries at any time. It cannot promise zero allocations and is never a durable cache.
See [sync.Pool](https://pkg.go.dev/sync#Pool).

### 3. Keep pointers out of bulk storage.

The collector skips the contents of pointer-free memory (`[]byte`, slices of plain
structs, indices instead of pointers), so large backing stores should hold none. That
memory still counts toward the GC's heap target.

### 4. Prove "zero garbage" with a measurement.

A claim that an operation does not allocate needs a benchmark with `b.ReportAllocs()` or a
test with `testing.AllocsPerRun`. That proves it for the one operation measured, never for
the program as a whole. See [testing](https://pkg.go.dev/testing#AllocsPerRun).

### Checklist

- [ ] On a hot path, did a profile or `-gcflags=-m` show where it allocates?
- [ ] Are short-lived buffers reused, without relying on `sync.Pool` to keep anything?
- [ ] Is large backing storage free of pointers?
- [ ] Is every "does not allocate" claim backed by `AllocsPerRun` or `ReportAllocs`?

## Write idiomatic Go

A seam that is a behaviour is an interface, implemented by named types; where only
the type varies, it is generic. A `func(...)` signature passed as a parameter, kept
in a field or taken by an option is not the abstraction: `deploy.Addresses`, with
`Forged`, `Mirrored` and `HTTPS` implementing it, is what a clone reaches a
repository through, not a function it was handed.

### Checklist

- [ ] Is a function-typed parameter, field or option standing in for something
      with implementations? Make it an interface.
- [ ] Do the implementations differ only in a type? Make it generic.
- [ ] Does a test implement the interface with a small named type rather than a
      literal it adapts?
- [ ] Was a func-typed seam found nearby converted rather than copied?

## Tests wait on facts that stay true

A test that waits for a condition and then asserts must wait on a fact that, once
true, stays true: a counter that only grows, an entry in an append-only journal,
raft's term. Then it asserts only what that fact implies. How many answers a cache
holds, how many sessions are live and which node leads are instants. The component's
own contract lets each of them change between the wait and the assertion, and under
load they do.

- What the contract promises at once, check on the sample that ended the wait. What
  it promises only eventually, put in the wait.
- A request the contract says to send again (`Unavailable`) is sent again, as a
  caller would send it. No other answer is a reason to send it again.
- A role is an instant. A step that needs a node not leading reads the node's term,
  checks that another node leads in that same term, runs, and reads the node's term
  again. A term has at most one leader, so a node whose term is still one another
  node leads never led during the step. Checking only that the node does not lead is
  not enough: a node campaigning in a term it began does not lead yet, and can win
  that same term while the step runs.
- A loop the node runs by itself is a second actor. A test counting what one cycle
  did stops the node's own loop for as long as the test runs.

### Why this is a rule and not a preference

Each of these failed only under load, and each asserted something its component
never promised:

- A registry index test waited for `Held()==1` and took it to mean the answer was
  bound to a session. `pkg/protocolcache` caches an answer read before a session is
  live "briefly, and only until a session goes live". The test now waits for a live
  session before it reads, and `TestAnIndexAsksAgainWhatItReadBeforeItsSessionWasLive`
  pins the behaviour.
- The registry tests sent each keep once. A keep made while the index elects a leader
  is `Unavailable`, to be sent again. Retrying it showed a bug in the code, too:
  raft's own refusals, such as "not leader" or a group handing its state over, came
  out `Internal`, which no caller retries.
- `TestTheIndexIsWrittenFromAnyNode` picked a follower once, then asserted what a
  follower does over several calls while leadership could move.
- The worker's crons test read the list once, right after a publish. The change
  reaches the worker's cache on a session, after the publish has returned.
- `TestConcurrencyIsTheWorkloadsOwnNumber` ran one dispatcher cycle by hand and
  expected it to deliver all 20 items. The node's own claim loop ran beside it,
  claimed 8, and the cycle counted 12.

Not every failure under load is the test's. `TestANodeNamedAsHoldingWhatItDoesNotIsUnnamed`
looked like a flake and was data loss. The repair read the index, then checked a
keep's pin. In between, the keep finished and let the pin go, so the repair dropped
the only copy as a root no artifact named. A probe logging each release found it.
Reproduce first, then decide which side broke the contract.

### Converge rather than react

Where code reacts to an event, prefer a step that converges from whatever state it
finds and runs again on a tick over one that acts once per event. A missed or
reordered event then costs a tick, not a wrong state. The registry's repair is the
model: each pass reads the whole index and this node's own holdings and moves toward
where placement says the bytes belong. It runs at once, at each change of the index,
and every `Repair` otherwise.

### Checklist

- [ ] Does every wait end on a fact that stays true once it is true?
- [ ] Does the assertion follow from that fact, or from an instant beside it?
- [ ] Is each "eventually" property (eventually writable, eventually listed) inside
      the wait rather than after it?
- [ ] Does the test send again what the contract says to send again, and only that?
- [ ] Does a step that needs a role prove the role held for the whole step?
- [ ] Does a test counting one cycle's work stop every other actor that could do
      that work?
- [ ] Before the fix, did a run under `scripts/cap` with a CPU quota reproduce the
      failure and show its cause?

## Every stateful component runs the gauntlet

The gauntlet checks a component's behaviour over time. A component that keeps state
across calls (a queue, a log, a cache, an index) has a gauntlet when it has all five:

1. **A model.** A small Go type saying what the component promises, taken from its
   own docs and nothing else. For a component that behaves as one sequential object
   it implements `linearizable.Model`, or `linearizable.Keyed` when keys never touch
   each other.
2. **A checked history.** Concurrent callers drive the real component, each call's
   start, end and answer is recorded, and the history is checked against the model:
   by `pkg/linearizable` for a sequential object, as the raft cache is. A component
   whose contract is not linearizability checks its trace against its own model
   directly, as the protocol cache's `model_test.go` does. Leadership moves during
   the run wherever the component has a leader.
3. **Faults.** The same run under every fault profile of `p2p/peer/faults.go`: set
   `TAU_FAULTS` to `reliable`, `lossy`, `slow`, `reordering`, `duplicating` or
   `partitioned`. The test logs `TAU_FAULTS_SEED`, and setting it again replays the
   run.
4. **A CPU limit.** The same run starved of CPU, as `make test-starved` does through
   `scripts/cap`.
5. **Orderings.** A race between the component's own timers and its callers runs in
   every order of its points under `testing/synctest`, not in a time window.

A component in the list below has a gauntlet. One that is not on it has none yet,
whatever its other tests cover:

- the raft cache: `services/primitives/cache_history_test.go`;
- the log: `TestGauntletALogIsOneOrderInWhichEachIDLandsOnce` in
  `services/primitives/log_history_test.go`;
- the queue: `services/primitives/queue_model_test.go`, `queue_history_test.go` and
  `queue_orderings_test.go`;
- the protocol cache: `pkg/protocolcache` (`model_test.go`, `trace_test.go`,
  `driver_test.go`);
- a node's pins and its collector: `p2p/peer/pins_orderings_test.go` and
  `pins_history_test.go`.

### Why this is a rule and not a preference

The ordinary tests passed while each of these was wrong:

- Running the worker's tests on a lossy network showed its client running a call a
  second time on another worker. The first worker had run the call; only its answer
  was lost.
- A log append whose answer was lost and was sent again landed twice.
- The protocol cache's model showed its `Max` counting answers it no longer held.

A test that asserts what one call did on a reliable network never asks what the
component promises when calls overlap, repeat or vanish. The model says what it
promises, and the history shows whether it kept the promise.

### Checklist

- [ ] Does the component keep state across calls? Then does it have a gauntlet, and
      is it on the list above?
- [ ] Is every rule of the model in the component's docs, and every promise in the
      docs a rule of the model?
- [ ] Do the callers in the history send again exactly what the contract says to send
      again, as real callers do?
- [ ] Does the history pass under every fault profile and under the CPU limit, with
      the seed logged?
- [ ] When the check fails, was it reproduced from its seed and fixed at its cause,
      in the model or in the code, without loosening a rule?

## The kernel rechecks what tcc compiles

The kernel checks data: whether a compiled object is coherent. The gauntlet checks
behaviour over time. tcc's compile runs many mechanisms (lowering, reference
resolution, indexing, restriction to a region), and each can produce something the
schema says cannot exist. A small checker of its own rechecks their output and shares
no code with them:

- **Inside the compile:** `pkg/tcc/interp/kernel.go`. It runs on every compile
  (`compiler.go`) and every restriction (`restrict.go`), with the rules `identity`,
  `reference` and `index`. A violation fails the compile as `ErrIncoherent`, and its
  rule names the mechanism that broke.
- **On what runs:** `pkg/specs/checked.go`, generated by tcc-gen from the schema's
  declarations, with the rules `present`, `set`, `identity` and `reference`.
  `specs.Checked` runs before the builder's deploy encodes each region's view, and
  inside `specs.Load`. So a deploy that fails it is refused, and no node runs an
  object that fails it.

### Rules

- The kernel reads with the generic readers and repeats none of a mechanism's
  decisions. Never have it call the resolver, the index driver or the projector. A
  check that shares code with what it checks agrees with that code's bugs.
- `checked.go` is generated. Change the generator and regenerate it; the drift check
  refuses a hand edit.
- A violation is a bug in tcc, in a region's cut, or in the generator. Fix it there.
  Never narrow a rule to let an object through.
- A new kind of declaration gets an arm in the generated kernel.
  `TestEveryDeclarationTheKernelCanCheckHasAnArm` fails until it has one.

### Checklist

- [ ] Does a change to tcc's mechanisms keep every corpus project passing both
      kernels?
- [ ] Does a new declaration have its kernel arm, and a test that breaks it once?
- [ ] Was a violation fixed where it was produced, rather than by loosening the
      rule that caught it?
