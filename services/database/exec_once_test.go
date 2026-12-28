package database

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	dbclient "github.com/taubyte/tau/services/database/client"
	"github.com/taubyte/tau/services/database/model"
)

// losing is a postgres whose node runs a statement and loses the answer: the first
// exec's answer is lost as its loss says.
type losing struct {
	mu   sync.Mutex
	loss loss
	runs int
}

// loss is how the first exec's answer is lost.
type loss interface{ lose() }

// closedConn drops the node's connection to the caller before the node answers.
type closedConn struct {
	node   peer.Node
	caller libp2ppeer.ID
}

func (c closedConn) lose() { c.node.Host().Network().ClosePeer(c.caller) }

// brokenAnswer breaks the one stream the answer comes back on, after its headers.
type brokenAnswer struct{ *rpctest.Losing }

func (b brokenAnswer) lose() { b.Next() }

func (l *losing) Name() string        { return "postgres" }
func (l *losing) Types() []model.Type { return []model.Type{model.SQL} }
func (l *losing) Open(context.Context, model.Spec) (model.Conn, error) {
	return losingConn{l}, nil
}

func (l *losing) by(loss loss) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loss = loss
}

func (l *losing) ran() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.runs
}

type losingConn struct{ *losing }

func (losingConn) Close() error { return nil }

func (losingConn) Query(context.Context, string, ...any) (model.Rows, error) {
	return nil, errors.New("losing: no reads here")
}

func (c losingConn) Exec(context.Context, string, ...any) (model.Outcome, error) {
	c.mu.Lock()
	c.runs++
	runs, loss := c.runs, c.loss
	c.mu.Unlock()
	if runs == 1 {
		loss.lose()
	}
	return model.Outcome{Affected: 1, LastInsertID: int64(runs)}, nil
}

// AN EXEC THAT RAN AND LOST ITS ANSWER RUNS ONCE, even asked again as a guest is told
// to ask again after `unavailable`: the client asks the node again under the exec's
// id, and the node answers what the exec changed instead of running it again.
func TestAnExecThatLostItsAnswerRunsOnce(t *testing.T) {
	ctx := t.Context()
	db := &losing{}
	reached, s, caller := reachedVia(t, secretsDouble{value: "app:hunter2"}, db,
		rpc.Retry{First: 10 * time.Millisecond, For: 30 * time.Second})
	db.by(closedConn{node: s.node, caller: caller.ID()})

	var outcome wasmtier.Outcome
	var err error
	for range 3 {
		outcome, err = reached.Exec(ctx, grantOf(sqlID), "insert into t values (1)", nil)
		if err == nil || errors.Is(err, wasmtier.ErrStatementFailed) {
			break
		}
		t.Logf("asked again after %v (%s)", err, connect.CodeOf(err))
	}
	require.NoError(t, err)
	require.Equal(t, 1, db.ran(), "a statement that may have landed was run again")
	require.Equal(t, wasmtier.Outcome{Affected: 1, LastInsertID: 1}, outcome)
}

// AN EXEC WHOSE ANSWER BROKE ON ITS WAY BACK RUNS ONCE: the node ran it, and the one
// stream its answer came on reset after the answer's headers, which connect names no
// code a caller retries. The client asks again under the exec's id, unprompted.
func TestAnExecWhoseAnswerBrokeOnItsWayBackRunsOnce(t *testing.T) {
	ctx := t.Context()
	db := &losing{}
	_, _, caller := reachedVia(t, secretsDouble{value: "app:hunter2"}, db,
		rpc.Retry{First: 10 * time.Millisecond, For: 30 * time.Second})
	lossy, answers := rpctest.LoseOn(caller, dbclient.Protocol)
	db.by(brokenAnswer{answers})
	reached := dbclient.New(lossy)
	t.Cleanup(func() { reached.Close() })

	outcome, err := reached.Exec(ctx, grantOf(sqlID), "insert into t values (1)", nil)
	require.NoError(t, err, "an exec whose answer was lost was not asked again")
	require.Equal(t, 1, answers.Lost())
	require.Equal(t, 1, db.ran(), "a statement that landed was run again")
	require.Equal(t, wasmtier.Outcome{Affected: 1, LastInsertID: 1}, outcome)
}

// AN EXEC WITH NO ID RUNS EVERY TIME it is asked: nothing names it as one asked before.
func TestAnExecWithNoIdRunsEachTime(t *testing.T) {
	ctx := t.Context()
	db := &losing{runs: 1}
	_, s, _ := reachedVia(t, secretsDouble{value: "app:hunter2"}, db, rpc.Retry{})
	at := addressOf(ref(sqlID))

	for range 2 {
		_, err := s.exec(ctx, at, "", "insert into t values (1)", nil)
		require.NoError(t, err)
	}
	require.Equal(t, 3, db.ran())

	for range 2 {
		_, err := s.exec(ctx, at, "once", "insert into t values (1)", nil)
		require.NoError(t, err)
	}
	require.Equal(t, 4, db.ran())
}
