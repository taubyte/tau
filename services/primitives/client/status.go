package client

import (
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
)

// The one refusal table, read in both directions: the handler encodes a status, the
// tier maps to a guest's arm, the client and clock restore a sentinel. The arm a
// caller gets is chosen by p2p/rpc's short-circuit and invisible above this package,
// so the arms must share one table.
//
// Only the code survives a wire. A status exactly one row claims comes back as that
// refusal; a status several share comes back as none, with the answering node's
// sentence. See restores and the property test over every row.

// refusal is one row: a refusal this service names, the status it travels as,
// and the arm the compute tier answers a guest with.
type refusal struct {
	err  error
	code connect.Code

	// arm is the pkg/invoke/wasm sentinel a guest's ABI has a variant for, or
	// nil where it has none. It is on the ROW and not on the translation, so
	// the local arm and the remote arm cannot pick differently.
	arm error
}

// refusals is the table. Anything unnamed is Unavailable, not Internal: it came from
// a store and the caller should retry elsewhere.
var refusals = []refusal{
	// AN ADDRESS WITH A HOLE IN IT is the caller's, and its refusals are told apart
	// by their sentence rather than by their status.
	{err: ErrNoProject, code: connect.CodeInvalidArgument},
	{err: ErrNoEnvironment, code: connect.CodeInvalidArgument},
	{err: ErrNoID, code: connect.CodeInvalidArgument},
	{err: ErrNoItemID, code: connect.CodeInvalidArgument},
	{err: ErrStartWithRun, code: connect.CodeInvalidArgument},
	{err: ErrNoRecordID, code: connect.CodeInvalidArgument},
	{err: ErrNoKey, code: connect.CodeInvalidArgument},
	{err: ErrNoInstance, code: connect.CodeInvalidArgument},
	{err: ErrInstanceUndeclared, code: connect.CodeInvalidArgument},

	// A CURSOR THIS LOG CANNOT READ FROM IS THE CALLER'S TO FIX, by starting
	// from the beginning — which is what makes it the caller's mistake rather
	// than a miss. It is a status of its own so the tier can be handed back the
	// arm its ABI actually has.
	{err: ErrBadCursor, code: connect.CodeOutOfRange, arm: wasmtier.ErrBadCursor},

	// A NODE THAT RUNS NO CLOCK IS A FailedPrecondition AND NOT Unimplemented.
	// It serves the call — every other primitives node does the same thing with
	// it — and what is missing is a compute view this node happens not to have,
	// so the leader's answer is to task somebody else rather than to stop.
	{err: ErrNotASync, code: connect.CodeFailedPrecondition},
	{err: ErrNotACache, code: connect.CodeFailedPrecondition},
	{err: ErrWrongType, code: connect.CodeFailedPrecondition},
	{err: ErrNoClock, code: connect.CodeFailedPrecondition},

	// UNIMPLEMENTED AND NOT FailedPrecondition, because nothing the caller can
	// change makes the call succeed: this cloud does not serve that type or
	// that consensus, and the fix is a release rather than a retry.
	{err: ErrTypeUnserved, code: connect.CodeUnimplemented},
	{err: ErrConsensusUnserved, code: connect.CodeUnimplemented},
	{err: ErrInstanceUnserved, code: connect.CodeUnimplemented},

	// ONE STATUS STANDS FOR TWO REFUSALS HERE — a resource nobody declared, and
	// an item this queue does not hold — so neither name survives the wire and
	// the arm is what a caller acts on.
	{err: ErrNotDeclared, code: connect.CodeNotFound, arm: wasmtier.ErrNotFound},
	{err: ErrNoSuchDelivery, code: connect.CodeNotFound, arm: wasmtier.ErrNotFound},
	{err: ErrNoEntry, code: connect.CodeNotFound, arm: wasmtier.ErrNotFound},

	// A STALE DELIVERY IS NOT A MISS AND NOT A RETRY. The item exists and
	// somebody else has it now; the caller's work was not applied and must not
	// be repeated against this token.
	{err: ErrStaleDelivery, code: connect.CodeAlreadyExists},

	{err: ErrTooLarge, code: connect.CodeResourceExhausted, arm: wasmtier.ErrRecordTooLarge},

	// A NODE THAT MAY NOT WRITE IS ITS OWN STATUS, told apart from Unavailable
	// on purpose: both are retries, and only this one carries a node to retry
	// AT. Folding it into the generic one would tell a guest the cloud was down
	// when one node was simply not the writer.
	{err: ErrNotLeading, code: connect.CodeAborted, arm: wasmtier.ErrNotWritable},

	// A FULL QUEUE IS A RETRY, LATER: the guest's queue has no arm of its own for
	// it, and unavailable is what tells it to come back. The sentence says why.
	{err: ErrQueueFull, code: connect.CodeUnavailable},
	{err: ErrForming, code: connect.CodeUnavailable},
	{err: ErrUncertain, code: connect.CodeUnavailable},
	{err: ErrLeadMoved, code: connect.CodeUnavailable},
	{err: ErrClosed, code: connect.CodeUnavailable},
	{err: ErrNoLinks, code: connect.CodeUnavailable},
}

// restores is the sentinel a status comes back as, present only for a status one row
// claims alone. armByCode is the tier's arm by status; rows sharing a status must
// share an arm, enforced at init.
var (
	restores  = map[connect.Code]error{}
	armByCode = map[connect.Code]error{}
)

// init derives both lookups from the table, and REFUSES A TABLE THAT CANNOT BE
// READ BOTH WAYS rather than letting it answer inconsistently at run time. The
// condition is static — it is a literal above — so a table that panics here
// panics on the first build that loads this package, never on a request.
func init() {
	claims := map[connect.Code]int{}
	for _, r := range refusals {
		if claims[r.code] > 0 && armByCode[r.code] != r.arm {
			panic(fmt.Sprintf("primitives: %s carries two arms: %v and %v",
				r.code, armByCode[r.code], r.arm))
		}
		claims[r.code]++
		armByCode[r.code] = r.arm
		restores[r.code] = r.err
	}

	// A STATUS TWO ROWS CLAIM NAMES NEITHER. Restoring one of the two would
	// assert something the wire did not say.
	for code, count := range claims {
		if count > 1 {
			delete(restores, code)
		}
	}
}

// Wire is how a failure leaves the service: the table read forwards. Every
// connect.NewError the service answers with goes through it.
func Wire(err error) error {
	if err == nil {
		return nil
	}
	return connect.NewError(codeOf(err), err)
}

// codeOf is the status a refusal travels as. One a leader answered a forwarded call
// with keeps the status it came with, which a row it shares cannot name.
func codeOf(err error) connect.Code {
	if code, known := statusOf(err); known {
		return code
	}
	return connect.CodeUnavailable
}

// statusOf is the status a refusal names: its row's, or the one it came with.
func statusOf(err error) (connect.Code, bool) {
	if r, named := rowOf(err); named {
		return r.code, true
	}
	if ce := new(connect.Error); errors.As(err, &ce) {
		return ce.Code(), true
	}
	return 0, false
}

// Writes are the service's writes carrying an id, as rpc.Retry.Repeat asks them.
type Writes struct{}

// Again reports whether a refusal is one to ask again: a call that never reached
// the service, one whose answer was lost on the way back, or one whose status is a
// retry. Only a write carrying an id may be asked again after an answer that it may
// have landed.
func (Writes) Again(err error) bool {
	if rpc.Unreached(err) || rpc.Lost(err) {
		return true
	}
	code, known := statusOf(err)
	return known && (code == connect.CodeUnavailable || code == connect.CodeAborted)
}

// Reads are the service's calls that change nothing, as rpc.Retry.Repeat asks them:
// asked again on all a write carrying an id is, since running one twice runs nothing
// twice.
type Reads struct{}

func (Reads) Again(err error) bool { return Writes{}.Again(err) }

// rowOf is the table row a refusal matches, walked in declaration order.
func rowOf(err error) (refusal, bool) {
	for _, r := range refusals {
		if errors.Is(err, r.err) {
			return r, true
		}
	}
	return refusal{}, false
}

// TierError puts the tier's arm on a refusal the service produced in this process;
// anything without an arm passes through with its own sentence.
func TierError(err error) error {
	if err == nil {
		return nil
	}
	r, _ := rowOf(err)
	return armed(r.arm, err)
}

// restored is the table read backwards: a status from another node becomes the
// refusal a local call would have produced, where the status names one.
//
// THE STATUS STAYS IN THE CHAIN BESIDE THE NAME, and so does the sentence the
// answering node wrote. A wrap that kept only the name would leave
// connect.CodeOf answering Unknown about an answer the service was perfectly
// clear about, and an operator reading this node's guess at what happened
// rather than what did.
func restored(err error) error {
	if err == nil {
		return nil
	}
	if sentinel, named := restores[connect.CodeOf(err)]; named {
		return fmt.Errorf("%w: %w", sentinel, err)
	}
	return err
}

// remoteError is what a caller of [Client] gets: the refusal restored, with the
// tier's arm in front of it — the same two things TierError puts there for a
// call that never left the service's process.
func remoteError(err error) error {
	if err == nil {
		return nil
	}
	return armed(armByCode[connect.CodeOf(err)], restored(err))
}

// taskError is remoteError WITHOUT the tier's arm, and the difference is who is
// asking. A tasking has no guest and no ABI behind it — the caller is this
// service's own leader, and the one thing it acts on is whether the window was
// taken — so an arm meant for a guest's variant would be noise in a chain
// nothing reads it from.
func taskError(err error) error { return restored(err) }

// armed puts an arm in front of a refusal, keeping both in the chain.
//
// BOTH SENTINELS STAY. The tier's arm is what a guest sees and this service's
// is what an operator reads — NotLeading carries the node that may write — so
// wrapping one in the other's SENTENCE would throw away the half nobody above
// the seam can reconstruct.
func armed(arm, err error) error {
	if arm == nil {
		return err
	}
	return fmt.Errorf("%w: %w", arm, err)
}

// CacheArm is the cache's own arm for a value too large: a guest's cache has a
// variant for a value larger than the whole cache, which the record ceiling's arm
// is not.
func CacheArm(err error) error {
	if errors.Is(err, wasmtier.ErrRecordTooLarge) {
		return armed(wasmtier.ErrTooLarge, err)
	}
	return err
}
