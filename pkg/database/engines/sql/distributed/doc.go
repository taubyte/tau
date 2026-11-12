// Package distributed backs the `sql` data model with tau's own engine, musql, a
// pure-Go SQLite. A SQLite database is a file, not keyed rows, so this engine gets a
// directory provider (Files) rather than a store, and replication is musql's own.
//
// Every database is opened with replication.Open, so tables a guest creates later
// replicate too. Copies meet on a topic derived from the prefix (topicOf), joined
// through WithSync.
//
//   - crdt: every node writes and copies converge. Constraints hold on a node's own
//     writes; a peer's rows apply without them, so two nodes writing one UNIQUE
//     value keep the newer row and hold the other back until the value is free.
//   - raft: one node writes, the leader of the database's raft group (WithRaft), and
//     every commit goes through the group's log before it returns, so the writer
//     checks every constraint and the others hold what it holds. A node that does
//     not lead refuses writes with replication.ErrNotWriter. Without groups, raft
//     is refused by name (ErrRaft).
//
// No node registers this engine yet.
package distributed
