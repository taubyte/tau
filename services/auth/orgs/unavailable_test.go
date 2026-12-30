package orgs

import (
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/raft"
)

// A write raft refuses, as a group handing its state over or a node no longer
// leading does, is one to send again, as musql's own refusal is: over the wire it is
// Unavailable, never Internal.
func TestAWriteRaftRefusesIsOneToSendAgain(t *testing.T) {
	for _, refused := range []error{replication.ErrNotWriter, raft.ErrNotLeader, raft.ErrLeadershipLost, raft.ErrFrozen, raft.ErrShutdown} {
		err := fmt.Errorf("txn: making the tables: %w", refused)
		require.True(t, Unavailable(err), "%v", err)
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(err)), "%v", err)
	}
	for _, answered := range []error{ErrTaken, ErrNotFound, errors.New("the disk is gone")} {
		require.False(t, Unavailable(fmt.Errorf("wrapped: %w", answered)), "%v", answered)
	}
}
