package fake

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	gossh "golang.org/x/crypto/ssh"

	"github.com/taubyte/tau/pkg/git/repokey"
)

// ssh.go is a served forge's repositories as pkg/git/serve reaches them over ssh,
// to deploy keys only: a connection reads a repository when the key it signed with
// is one installed on that repository, and nothing pushes, because deploy keys
// here are read-only.

// HostKey is the ssh host key this forge answers with, as an authorized_keys
// line, for pinning.
func (s *Served) HostKey() string {
	return strings.TrimSpace(string(gossh.MarshalAuthorizedKey(s.ssh.HostKey())))
}

// Admits lets every key in; which repository it may read is decided per command,
// against the deploy keys installed on that repository.
func (c *core) Admits(gossh.PublicKey) bool { return true }

// Reads is the repository path names, when key is a deploy key installed on it.
func (c *core) Reads(path string, key gossh.PublicKey) (*transport.Endpoint, error) {
	path = strings.TrimSuffix(strings.TrimPrefix(path, "/"), ".git")
	notFound := fmt.Errorf("fake: repository %q not found", path)
	k, err := repokey.Parse("https://" + c.shape.Host + "/" + path + ".git")
	if err != nil {
		return nil, notFound
	}
	ep, err := c.deployKeyReads(k, key.Marshal())
	if err != nil {
		return nil, notFound
	}
	c.ensureStore(ep)
	return ep, nil
}

func (c *core) deployKeyReads(k repokey.Key, pub []byte) (*transport.Endpoint, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.lookup(k)
	if !ok {
		return nil, transport.ErrRepositoryNotFound
	}
	for _, rec := range c.deploy {
		if rec.key != r.key {
			continue
		}
		installed, _, _, _, err := gossh.ParseAuthorizedKey([]byte(rec.pub))
		if err == nil && bytes.Equal(installed.Marshal(), pub) {
			return transport.NewEndpoint("/" + r.key.FullName())
		}
	}
	return nil, transport.ErrRepositoryNotFound
}
