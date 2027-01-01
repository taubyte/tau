// Package policy decides which v2 RPCs the bridge forwards.
//
// The bridge calls every service AS ITS OWN SWARM PEER, and in a community
// cloud a swarm peer is trusted. So whoever reaches the local listener borrows
// that trust, and this table is the only thing narrowing it. It is an explicit
// list rather than a naming rule ("Get* is a read") because the names lie in
// both directions: RepositoryService.Get returns a deploy key, and
// KeyringService.Partial is a read nobody outside the swarm needs.
//
// A method missing from the table is refused. policy_test.go holds the table
// equal to the generated descriptors, so a new RPC fails the build of this
// module's tests until someone classifies it.
package policy

import (
	"fmt"
	"slices"
	"strings"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/taubyte/tau/p2p/rpc"
)

type Class int

const (
	// Unknown is a method the table does not name. It is never forwarded.
	Unknown Class = iota
	// Read observes cloud metadata: projects, deployments, jobs, fleet state.
	Read
	// Sensitive is a read that returns key material or tenant data:
	// secrets, certificates, deploy keys, hook secrets, database contents.
	Sensitive
	// Write mutates state, executes code, or is an internal replication or
	// consensus call no outside client should drive.
	Write
)

func (c Class) String() string {
	switch c {
	case Read:
		return "read"
	case Sensitive:
		return "sensitive"
	case Write:
		return "write"
	}
	return "unknown"
}

const (
	R = Read
	S = Sensitive
	W = Write
)

// Table maps a full service name to its methods' classes.
// Protocols is the libp2p protocol of every service the table classifies, once each.
func Protocols() []protocol.ID {
	seen := map[protocol.ID]bool{}
	var out []protocol.ID
	for svc := range Table {
		id := rpc.Protocol(svc)
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

var Table = map[string]map[string]Class{
	"tau.manifests.v1.ManifestsService": {
		"Publish": W, "Resolve": R, "Object": R, "Environments": R,
		"ResolveHost": R, "ResolveView": R, "Assigned": R, "Manifest": R, "Revisions": R,
		// A reader's session over what it caches, and its releases: a session names
		// entry numbers, never what they hold.
		"Watch": R, "Forget": R,
	},
	"tau.plm.v1.QueueService": {"Enqueue": W},
	"tau.plm.v1.JobService": {
		"Get": R, "List": R, "Cancel": W, "Retry": W, "Follow": R,
	},
	// A builder's runs: what plm hands it, which no outside client drives.
	"tau.builder.v1.BuilderService": {"Plan": W, "Build": W, "Cancel": W, "Seal": W, "Follow": R},
	// Verifying says who a token is.
	"tau.auth.v1.IdentityService": {"Admit": S, "Verify": S},
	// Every call that ends in a session or a forge token mints a credential,
	// so it is a write.
	"tau.auth.v1.SessionService": {
		"Providers": R, "Login": W, "Refresh": W, "Logout": W, "Authorize": W,
		"Exchange": W, "DeviceStart": W, "DevicePoll": W, "Pasted": W,
		"Whoami": S, "Renew": W, "SignUp": W,
	},
	// Who holds which role is tenant data; a link carries a hook secret and a
	// deploy key.
	"tau.auth.v1.OrgService": {
		"CreateOrg": W, "ListOrgs": R, "DeleteOrg": W,
		"CreateSpace": W, "ListSpaces": R, "DeleteSpace": W,
		"ListMembers": S, "SetMemberRole": W, "RemoveMember": W,
		"Invite": W, "ListInvitations": S, "AcceptInvitation": W, "DeclineInvitation": W,
		"CreateProject": W, "ListProjects": R, "GetProject": R,
		"LinkRepository": W, "UnlinkRepository": W, "ListLinks": R,
	},
	// A link's credentials are its webhook secret and deploy key; proving a link and
	// saying whether its key reads are forge's writes. A project's names spell its
	// generated names, which are public. Every project is the operator's listing.
	"tau.auth.v1.LinkService": {"Links": R, "HookSecret": S, "DeployKey": S, "Role": R, "Prove": W, "KeyRead": W, "Named": R, "Projects": R},
	// The tokens are ciphertexts only a passkey opens, but whose they are is
	// tenant data.
	"tau.auth.v1.GitTokenService": {
		"AddPasskeyKey": W, "ListPasskeyKeys": S, "RemovePasskeyKey": W,
		"StoreGitToken": W, "GetGitToken": S, "ListGitTokens": S,
	},
	"tau.auth.v1.ForgeTokenService": {"PasskeyKeys": S, "StoreGitToken": W},
	"tau.auth.v1.UserService": {
		"ListUsers": S, "CreateUser": W, "DeleteUser": W, "SetRole": W,
		"SetDisabled": W, "SetPassword": W, "CreateInvite": W, "ListInvites": S,
		"DeleteInvite": W, "CreateToken": W, "ListTokens": S, "RevokeToken": W,
	},
	"tau.raft.v1.RaftService": {
		"Set": W, "Get": R, "Delete": W, "Keys": R, "ExchangePeers": W,
		"Offer": R, "JoinVoter": W, "ClusterInfo": R, "ExportFSM": S, "HealAck": W,
	},
	// Every model's reads are database contents; a sql query may name a statement
	// that writes, so it is driven by no outside client either.
	"tau.database.v1.DatabaseService": {
		"KVGet": S, "KVPut": W, "KVDelete": W, "KVList": S, "KVDigest": R, "Hold": W,
		"SQLQuery": W, "SQLExec": W,
		"DocumentGet": S, "DocumentPut": W, "DocumentDelete": W, "DocumentFind": S,
		"VectorSearch": S, "VectorUpsert": W, "VectorDelete": W,
	},
	"tau.primitives.v1.PrimitivesService": {
		"QueueSend": W, "QueueClaim": W, "QueueSettle": W, "QueueDepth": R,
		"LogAppend": W, "LogRead": S, "CronTask": W,
		"CacheGet": S, "CachePut": W, "CacheDelete": W, "CacheList": S,
	},
	// A ring's public half and the keyring's health are metadata; a stored key is
	// key material, encrypted or not, and so is a partial decryption of one.
	"tau.keyring.v1.KeyringService": {
		"Rings": R, "Store": W, "Key": S, "Partial": S, "GenesisPartial": S, "Release": W, "Health": R,
	},
	"tau.keyring.v1.DealerService": {"Contribute": W, "Replay": S},
	// cm hands a certificate's private key out through Obtain, which may also order
	// one; Upload keeps a provided chain and key; a chain, an open HTTP-01 answer
	// (what any CA is served) and a session's entries are public.
	"tau.cm.v1.CertificateService": {"Certificate": R, "Obtain": S, "Upload": W, "Challenge": R, "Watch": R, "Forget": R},
	"tau.cm.v1.SettingsService":    {"Current": R},
	// A claim may mint the cloud's domain key; a proof records its outcome.
	"tau.cm.v1.DomainService": {"Claim": W, "Prove": W},
	// Assigning draws a deployment's label or a proxy's SRV id and records it; the
	// name assigned is public, in DNS.
	"tau.cm.v1.GeneratedDomainService": {"Assign": W, "Get": R},
	"tau.cm.v1.SrvService":             {"Assign": W, "Get": R},
	// A cm node forwards each write of its sealed secrets to the one leading its database.
	"tau.cm.v1.SealedService": {"Put": W, "Replace": W, "Delete": W},
	// A secret's name is tenant data too, so List is as sensitive as Get; a session
	// names entry numbers, never secrets.
	"tau.vault.v1.VaultService": {
		"Set": W, "Get": S, "List": S, "Delete": W, "Watch": R, "Forget": R,
	},
	// A report and a provisioning ask write what placement holds; advice names
	// nodes, cloud metadata.
	"tau.placement.v1.PlacementService": {
		"Update": W, "Advise": R, "Provision": W, "Watch": R, "Forget": R,
		"Listeners": R,
	},
	// What a node's services hold, which they report anyway. A release stops
	// instances, which only placement's collector asks for.
	"tau.placement.held.v1.HeldService": {"Placements": R, "Release": W},
	// Which artifact an identity names is cloud metadata; its bytes are a tenant's
	// build. Record and Held are between registry nodes. Watch and Forget are a
	// reader's session over what it caches, which names entry numbers only.
	"tau.registry.v1.RegistryService": {
		"Keep": W, "Resolve": R, "Read": S, "Record": W, "Held": W,
		"Watch": R, "Forget": R,
	},
	"tau.sqlsync.v1.SQLSyncService": {
		"ExchangeVV": W, "GetOps": S, "ExchangeAcks": W, "GetSnapshot": S,
	},
	// Every call but Crons runs a workload, a resolver, a validator or a guard as much
	// as a handler, or serves a package's files as a route says. Crons lists the
	// schedules a region's deployments declare.
	"tau.worker.v1.WorkerService": {
		"Invoke": W, "Transform": W, "Route": W, "Direct": W, "Authorize": W,
		"Lookup": W, "AdmitInstance": W, "AdmitRequest": W, "Files": W,
		"Crons": R,
	},
}

// Parse splits a ConnectRPC/gRPC path "/pkg.Service/Method".
func Parse(path string) (service, method string, err error) {
	p := strings.TrimPrefix(path, "/")
	i := strings.LastIndex(p, "/")
	if i <= 0 || i == len(p)-1 || strings.Contains(p[:i], "/") {
		return "", "", fmt.Errorf("%q is not /<service>/<method>", path)
	}
	return p[:i], p[i+1:], nil
}

// Of is the class of a method.
func Of(service, method string) Class {
	return Table[service][method]
}

// Allow is what an operator opened beyond reads.
type Allow struct {
	Writes    bool
	Sensitive bool
}

// Permits says whether a method of class c may be forwarded.
func (a Allow) Permits(c Class) bool {
	switch c {
	case Read:
		return true
	case Sensitive:
		return a.Sensitive
	case Write:
		return a.Writes
	}
	return false
}
