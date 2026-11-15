// Package protocolcache is a reader's cache of a service's answers, and the
// subscription that tells it when one changed: manifests' first, now any service's.
//
// It has no transport of its own. A service keeps a Server, hearing its database's
// writes through the database's observer; it answers a read through Bound, which
// binds the answer to what it was read from, and declares Watch and Forget in its own
// proto, over tau.protocolcache.v2's messages, delegating them to the Server. A reader caches answers in a Cache, read through
// the sessions a Watcher holds on the service's nodes; a cached answer is called,
// once, when anything it was read from changes, and is dropped then.
package protocolcache
