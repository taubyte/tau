// Package cm is the cloud manager of one region: what that region keeps once and
// that belongs to no project, no single node and no other service. Certificates
// are its first concern; proving a project's custom domains is its second
// (domain.go).
//
// Where the cloud names its zone, cm hosts the certificate store: a node that
// needs a certificate asks a cm node for it (Client), and the cm node leading cm's
// database orders it from the ACME CA, keeps it, and every cm node hands it out.
// See certificate.go.
//
// # One database, on raft
//
// The certificate store, cm's sealed secrets and the domain proofs are tables of
// one musql database on a raft group of cm's nodes (tables.go): the leader writes,
// a node that does not lead hands it what it writes, and every node reads its
// copy. DNS-01 values live in memory only, in a cache replicated between the
// nodes holding one (challenges.go).
package cm
