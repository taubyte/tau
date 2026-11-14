// Package secrets is the keyring client a service embeds, and the interface its own
// secrets are kept behind.
//
// A service keeps its secrets in a Store of its own -- mushql, kvdb, whatever it
// chooses -- sealed with symmetric keys it makes itself and names as its own
// architecture needs, stored in a ring of the keyring of its choice
// (services/keyring). The keyring holds those keys encrypted to its rings and never
// a secret; to use a key again, Secrets asks a threshold of its ring's members for
// partial decryptions and combines them here. A key in use stays hot in memory for
// a while.
//
// A secret is kept sealed: the key, version and ring it was sealed under, and the
// AES-GCM ciphertext (keyring's Sealed message), bound to its owner and name so it
// opens nowhere else.
//
// Rotation is the client's: once a ring newer than a key's exists, Secrets makes a
// new version of the key in a ring it chooses, re-encrypts the secrets sealed under
// it through Store.Replace, and deletes the old version from the keyring once
// nothing uses it.
package secrets
