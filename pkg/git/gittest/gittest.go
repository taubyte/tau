// Package gittest is an in-process git host over ssh, for tests that clone.
//
// It serves real repositories through pkg/git/serve, go-git's own upload-pack
// server, so a clone against it is a real clone. It pins nothing on its own
// side: the host key is generated per server and handed to the caller, which is
// what a clone pins, and the client keys it accepts are the caller's to say —
// none named is any key, which is enough to reach a host-key check and nothing
// more.
package gittest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/memory"
	gossh "golang.org/x/crypto/ssh"

	"github.com/taubyte/tau/pkg/git/serve"
)

// Server is one ssh git host on loopback.
type Server struct {
	// Addr is host:port, which is also the repokey host of what it serves.
	Addr string
	// HostKey is the key it answers with; a clone pins it.
	HostKey gossh.PublicKey

	ssh   *serve.SSH
	keys  [][]byte
	mu    sync.Mutex
	repos map[string]storer.Storer
}

// Served is how many fetches this server answered with a pack: what proves a
// refused clone read nothing, whatever the client did after.
func (s *Server) Served() int { return s.ssh.Packs() }

// NewServer starts a server that accepts the client keys named, or any key when
// none is.
func NewServer(t testing.TB, keys ...gossh.PublicKey) *Server {
	t.Helper()
	s := &Server{repos: map[string]storer.Storer{}}
	for _, k := range keys {
		s.keys = append(s.keys, k.Marshal())
	}
	ln := must(net.Listen("tcp", "127.0.0.1:0"))
	s.ssh = must(serve.ServeSSH(ln, s))
	t.Cleanup(func() { s.ssh.Close() })
	s.Addr = ln.Addr().String()
	s.HostKey = s.ssh.HostKey()
	return s
}

// Serve publishes st at path, "/owner/name.git".
func (s *Server) Serve(path string, st storer.Storer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.repos[path] = st
}

// URL is the ssh clone address of path.
func (s *Server) URL(path string) string { return "ssh://git@" + s.Addr + path }

// Load is server.Loader over what Serve published.
func (s *Server) Load(ep *transport.Endpoint) (storer.Storer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.repos[ep.Path]
	if !ok {
		return nil, transport.ErrRepositoryNotFound
	}
	return st, nil
}

// Admits is whether key is one the server was started with, or any key when it
// named none.
func (s *Server) Admits(key gossh.PublicKey) bool {
	if len(s.keys) == 0 {
		return true
	}
	return slices.ContainsFunc(s.keys, func(k []byte) bool { return bytes.Equal(k, key.Marshal()) })
}

// Reads is path, for any key admitted: every repository here is every key's.
func (s *Server) Reads(path string, _ gossh.PublicKey) (*transport.Endpoint, error) {
	return transport.NewEndpoint(path)
}

// KeyPair is an ed25519 client key: the private half in OpenSSH PEM, as a
// deploy key is stored, and the public half.
func KeyPair(t testing.TB) (private string, public gossh.PublicKey) {
	t.Helper()
	priv := ed25519Key()
	block := must(gossh.MarshalPrivateKey(priv, ""))
	signer := must(gossh.NewSignerFromKey(priv))
	return string(pem.EncodeToMemory(block)), signer.PublicKey()
}

// Repository is an in-memory repository with one commit on main holding
// files, and that commit's hash.
func Repository(t testing.TB, files map[string]string) (*memory.Storage, string) {
	t.Helper()
	st := memory.NewStorage()
	main := plumbing.NewBranchReferenceName("main")
	repo := must(gogit.InitWithOptions(st, memfs.New(), gogit.InitOptions{DefaultBranch: main}))
	wt := must(repo.Worktree())
	for name, body := range files {
		f := must(wt.Filesystem.Create(name))
		must(f.Write([]byte(body)))
		f.Close()
		must(wt.Add(name))
	}
	commit := must(wt.Commit("gittest", &gogit.CommitOptions{
		Author: &object.Signature{Name: "gittest", Email: "gittest@example.invalid", When: time.Unix(1700000000, 0)},
	}))
	return st, commit.String()
}

// must is for setup that cannot fail on a working machine: key generation,
// a loopback listener, an in-memory repository. Like regexp.MustCompile it
// panics rather than threading a test through each, and a panic still fails
// the test that hit it, with the stack.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func ed25519Key() ed25519.PrivateKey {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	return must(priv, err)
}
