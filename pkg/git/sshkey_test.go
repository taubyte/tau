package git

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
	gossh "golang.org/x/crypto/ssh"
	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/pkg/git/gittest"
)

func TestSSHKeyAsNeedsAnAccount(t *testing.T) {
	_, host := hostKey(t)
	assert.ErrorContains(t, SSHKeyAs("", clientKey(t), []gossh.PublicKey{host})(&Repository{}), "account")
}

func TestSSHKeyAsNeedsHostKeys(t *testing.T) {
	assert.ErrorContains(t, SSHKeyAs("git", clientKey(t), nil)(&Repository{}), "host keys")
}

func TestACloneIsOnlyAnsweredByThePinnedHost(t *testing.T) {
	server := gittest.NewServer(t)
	host := server.HostKey
	_, stranger := hostKey(t)
	addr := server.Addr
	key := clientKey(t)

	clone := func(pinned gossh.PublicKey) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := New(ctx,
			URL("ssh://git@"+addr+"/acme/pay.git"),
			Root(t.TempDir()),
			Output(io.Discard),
			SSHKeyAs("git", key, []gossh.PublicKey{pinned}))
		return err
	}

	err := clone(stranger)
	assert.ErrorContains(t, err, "not one pinned")

	err = clone(host)
	assert.Assert(t, err != nil, "this server holds no repository, so the clone cannot succeed")
	assert.Assert(t, !strings.Contains(err.Error(), "not one pinned"), "the pinned host was refused: %v", err)
}

func hostKey(t *testing.T) (gossh.Signer, gossh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	assert.NilError(t, err)
	signer, err := gossh.NewSignerFromKey(priv)
	assert.NilError(t, err)
	return signer, signer.PublicKey()
}

func clientKey(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	assert.NilError(t, err)
	block, err := gossh.MarshalPrivateKey(priv, "")
	assert.NilError(t, err)
	return string(pem.EncodeToMemory(block))
}

func TestRefusedIsTheHostTurningTheKeyAway(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	reader, pub := gittest.KeyPair(t)
	stranger, _ := gittest.KeyPair(t)
	server := gittest.NewServer(t, pub)
	st, _ := gittest.Repository(t, map[string]string{"README": "hi"})
	server.Serve("/acme/pay.git", st)
	pinned := []gossh.PublicKey{server.HostKey}
	_, otherHost := hostKey(t)

	list := func(url, key string, hosts []gossh.PublicKey) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := ListRemote(ctx, URL(url), SSHKeyAs("git", key, hosts))
		return err
	}
	assert.NilError(t, list(server.URL("/acme/pay.git"), reader, pinned))
	assert.Assert(t, Refused(list(server.URL("/acme/pay.git"), stranger, pinned)), "a key the host does not let in")
	assert.Assert(t, Refused(list(server.URL("/acme/gone.git"), reader, pinned)), "a repository the host says is not there")

	err := list(server.URL("/acme/pay.git"), reader, []gossh.PublicKey{otherHost})
	assert.Assert(t, err != nil && !Refused(err), "a host that is not the one pinned refused nothing: %v", err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NilError(t, err)
	gone := "ssh://git@" + ln.Addr().String() + "/acme/pay.git"
	assert.NilError(t, ln.Close())
	err = list(gone, reader, pinned)
	assert.Assert(t, err != nil && !Refused(err), "a host out of reach refused nothing: %v", err)
	assert.Assert(t, !Refused(nil))
	assert.Assert(t, Refused(fmt.Errorf("listing: %w", transport.ErrAuthorizationFailed)), "an https credential turned away")
}
