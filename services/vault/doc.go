// Package vault keeps developers' secrets, per project environment: what a
// project's model, database and stream credentials name.
//
// The vault is a keyring client like any other service (the keyring client's
// Secrets). Each project environment's secrets are sealed under that environment's
// own symmetric key, which lives in a ring of the keyring, and kept in the vault's
// own replicated database, one per region. The vault holds each project's secrets
// and makes them available to the services that serve its resources. A service
// needing secrets of its own keeps them itself through the keyring's client, as
// auth and cm do; the vault is one more such user. It answers tau nodes only, over
// p2p: control forwards developers' writes, once the caller's role on the project
// allows them, and a worker, a builder, a gateway or a proxy reads what the
// project's resources are granted.
//
// A worker keeps a secret it read for as long as the resource using it lives, and
// subscribes to its changes: a Get sent with a Watch session binds the secret to
// it, and the vault names it on the session, once, when it is set again or deleted
// -- here, or by a merge from another vault node.
package vault
