// Package ingress is build's public side, the part of a cloud a stranger can
// reach. It takes the job API off the internet, establishes the caller may cause
// what they ask, and hands the rest to plm's jobs (services/plm/jobs), on this
// node or another plm node over p2p. It holds no clone credentials, runtime or
// publish rights and serves no RPC. The git hosts' webhooks are forge's
// (services/forge), which hands plm's queue a verified push over p2p.
//
// Trust runs one way: this side asks jobs and is never asked; there is no
// rpc.Listen here (boundary_test.go). Jobs sees only the calling node's identity,
// so authorization happens here: every route checks the caller's role on the
// project it touches (authz.go). That check costs this cloud something, so it
// sits behind an admission gate (ratelimit.go).
//
// Dependencies are interfaces (config.go), so every route runs on httptest with
// fakes. It binds net/http, not pkg/http (ingress.go).
package ingress
