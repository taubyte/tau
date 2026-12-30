// Package keyring makes rings and keeps the symmetric keys clients store in them.
//
// # How it works
//
// A ring is an asymmetric key the keyring's nodes make together: a Pedersen
// distributed key generation over Ristretto255 (tdh). No node holds a
// ring's private scalar; each peer holds one share of it, in its own local
// storage, sealed at rest. The node leading the keyring's raft group starts every
// round: when the roster changes, and when the newest ring is older than
// WithRingEvery. Every ring stays usable until no stored key is encrypted to it.
//
// A client makes its own symmetric key, encrypts it with a ring's public half and
// stores it here, under its own name; the keyring's client (Client.Secrets) does
// that for a service. A stored key is versioned in the raft group: at most
// WithMaxVersions versions, and at least WithMinInterval between two. A Store
// inside that interval stores nothing and answers with the newest version, so two
// nodes of one service minting at once end with one key. To use a stored key, the
// client asks a threshold of the ring's peers for a partial decryption, each made
// with its own share against the key the request names, and combines them itself.
//
// Groups formed apart can each store a copy of one version, and once they merge the
// keyring keeps every copy: each is its own entry, named by its version and a copy
// id made from what was stored. Every node orders copies the same way, by version,
// then when stored, then copy id, and the last is the newest. A client seals and
// opens by version and copy, and its rotation moves what is sealed under any other
// copy to the newest; a ring stays while any copy is encrypted to it.
//
// The keyring never holds a secret. Each client keeps its secrets, encrypted with
// its keys, in its own store.
//
// # What this defends against
//
//   - A copy of the raft group's state reveals no symmetric key: it holds rings'
//     public halves and keys encrypted to them.
//   - The shares of fewer than threshold peers open nothing.
//   - A stolen data directory alone does not open a node's shares when an at-rest
//     key is configured (Config.Key).
//   - A peer dealing a malformed contribution: every contribution is checked
//     against its Feldman commitment, and a rebuilt share against the ring's
//     verification vector.
//   - A peer used as a decryption oracle: a partial is only ever computed
//     against a stored key the request names, never against bytes a caller
//     supplies.
//
// # What it does not defend against
//
//   - A peer on the swarm. Any peer that reaches threshold peers can ask each
//     for a partial of any stored key. Being a peer of the swarm is the boundary.
//   - The client that fetches a key: it holds the key in memory while it is hot.
//   - Threshold or more peers compromised.
//   - Small rosters: at two peers the threshold is one, and at one peer its
//     share is the ring's private key.
package keyring
