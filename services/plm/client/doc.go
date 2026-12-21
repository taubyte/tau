// Package client is plm's contract: its name and protocol, and the client another
// service hands plm a verified push with and reads its jobs through. p2p/rpc dials a
// named peer and p2p/discovery names peers; this joins them with a bounded pool that
// walks to the next peer on refusal, which is also what plm dials auth's identities
// with.
//
// Pool.Do walks peers one at a time, never an implicit N-way send. Adapters return
// their own concrete types; interface satisfaction is asserted in tests. Auth is
// dialled through its generated client, never services/auth.
package client
