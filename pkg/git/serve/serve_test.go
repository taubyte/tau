package serve_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	gogit "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/taubyte/tau/pkg/git"
	"github.com/taubyte/tau/pkg/git/serve"
)

// repos is a host's repositories by path, read by one key.
type repos struct {
	mu     sync.Mutex
	stores map[string]*memory.Storage
	reader []byte
}

func newRepos(reader gossh.PublicKey) *repos {
	r := &repos{stores: map[string]*memory.Storage{}}
	if reader != nil {
		r.reader = reader.Marshal()
	}
	return r
}

func (r *repos) Load(ep *transport.Endpoint) (storer.Storer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.stores[ep.Path]
	if !ok {
		return nil, transport.ErrRepositoryNotFound
	}
	return st, nil
}

func (r *repos) Admits(key gossh.PublicKey) bool {
	return r.reader == nil || bytes.Equal(r.reader, key.Marshal())
}

func (r *repos) Reads(path string, _ gossh.PublicKey) (*transport.Endpoint, error) {
	if strings.Contains(path, "private") {
		return nil, errors.New("serve_test: not this one")
	}
	return transport.NewEndpoint(path)
}

func (r *repos) add(path string) *memory.Storage {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := memory.NewStorage()
	r.stores[path] = st
	return st
}

func commitInto(t *testing.T, st *memory.Storage) plumbing.Hash {
	t.Helper()
	repo, err := gogit.InitWithOptions(st, memfs.New(), gogit.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")})
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	f, err := wt.Filesystem.Create("README")
	require.NoError(t, err)
	_, err = f.Write([]byte("hi"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	_, err = wt.Add("README")
	require.NoError(t, err)
	at := &object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}
	h, err := wt.Commit("first", &gogit.CommitOptions{Author: at, Committer: at})
	require.NoError(t, err)
	return h
}

// uploadClient is the client end of an upload-pack exchange that sends its
// request in parts, one per read, and records the order the server reads and
// writes in.
type uploadClient struct {
	parts  []part
	events []string
	out    bytes.Buffer
	// end is what a read past the last part returns; nil is the client closing
	// its input, io.EOF.
	end error
}

type part struct {
	name string
	data []byte
}

func (c *uploadClient) Read(p []byte) (int, error) {
	if len(c.parts) == 0 {
		if c.end != nil {
			return 0, c.end
		}
		c.events = append(c.events, "read the close")
		return 0, io.EOF
	}
	n := copy(p, c.parts[0].data)
	c.parts[0].data = c.parts[0].data[n:]
	c.events = append(c.events, "read "+c.parts[0].name)
	if len(c.parts[0].data) == 0 {
		c.parts = c.parts[1:]
	}
	return n, nil
}

func (c *uploadClient) Write(p []byte) (int, error) {
	if len(c.events) == 0 || c.events[len(c.events)-1] != "write" {
		c.events = append(c.events, "write")
	}
	return c.out.Write(p)
}

func pkts(t *testing.T, write func(*pktline.Encoder) error) []byte {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, write(pktline.NewEncoder(&b)))
	return b.Bytes()
}

func wants(t *testing.T, head plumbing.Hash) part {
	return part{"wants", pkts(t, func(e *pktline.Encoder) error {
		if err := e.Encodef("want %s ofs-delta\n", head); err != nil {
			return err
		}
		return e.Flush()
	})}
}

func endpoint(t *testing.T, path string) *transport.Endpoint {
	t.Helper()
	ep, err := transport.NewEndpoint(path)
	require.NoError(t, err)
	return ep
}

func TestUploadPackAnswersOnlyOnceTheRequestHasEnded(t *testing.T) {
	r := newRepos(nil)
	head := commitInto(t, r.add("/acme/repo"))

	client := &uploadClient{parts: []part{
		wants(t, head),
		{"done", pkts(t, func(e *pktline.Encoder) error { return e.Encodef("done\n") })},
	}}
	packed, err := serve.UploadPack(context.Background(), client, r, endpoint(t, "/acme/repo"))
	require.NoError(t, err)
	require.True(t, packed)

	require.Equal(t, []string{"write", "read wants", "read done", "read the close", "write"}, client.events,
		"the refs, then the whole request and its close, and only then the pack")
	require.Contains(t, client.out.String(), "PACK")
}

func TestUploadPackAnswersNothingToABrokenRequest(t *testing.T) {
	r := newRepos(nil)
	head := commitInto(t, r.add("/acme/repo"))

	broken := errors.New("connection reset")
	client := &uploadClient{end: broken, parts: []part{wants(t, head)}}
	packed, err := serve.UploadPack(context.Background(), client, r, endpoint(t, "/acme/repo"))
	require.ErrorIs(t, err, broken)
	require.False(t, packed)
	require.NotContains(t, client.out.String(), "PACK")
}

func TestUploadPackStopsAtTheRefsForAListing(t *testing.T) {
	r := newRepos(nil)
	commitInto(t, r.add("/acme/repo"))

	for name, client := range map[string]*uploadClient{
		"a flush":  {parts: []part{{"flush", pktline.FlushPkt}}},
		"a close":  {},
		"a broken": {end: errors.New("reset")},
	} {
		packed, err := serve.UploadPack(context.Background(), client, r, endpoint(t, "/acme/repo"))
		if name == "a broken" {
			require.Error(t, err, name)
		} else {
			require.NoError(t, err, name)
		}
		require.False(t, packed, name)
		require.NotContains(t, client.out.String(), "PACK", name)
	}
}

func TestUploadPackRefusesWhatItCannotServe(t *testing.T) {
	r := newRepos(nil)
	_, err := serve.UploadPack(context.Background(), &uploadClient{}, r, endpoint(t, "/no/such"))
	require.ErrorIs(t, err, transport.ErrRepositoryNotFound)

	r.add("/acme/empty")
	empty := &uploadClient{}
	packed, err := serve.UploadPack(context.Background(), empty, r, endpoint(t, "/acme/empty"))
	require.NoError(t, err, "an empty repository advertises nothing, which is no refusal")
	require.False(t, packed)
	require.NotContains(t, empty.out.String(), "PACK")

	head := commitInto(t, r.add("/acme/repo"))
	garbled := &uploadClient{parts: []part{{"garbage", []byte("zzzz-not-a-pkt-line")}}}
	_, err = serve.UploadPack(context.Background(), garbled, r, endpoint(t, "/acme/repo"))
	require.Error(t, err)

	unknown := plumbing.NewHash(strings.Repeat("ab", 20))
	require.NotEqual(t, head, unknown)
	missing := &uploadClient{parts: []part{wants(t, unknown)}}
	_, err = serve.UploadPack(context.Background(), missing, r, endpoint(t, "/acme/repo"))
	require.Error(t, err, "a want of nothing held is no pack")
}

// failingWriter refuses every write: a client gone before the refs reach it.
type failingWriter struct{ uploadClient }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("gone") }

func TestUploadPackStopsAtAClientThatIsGone(t *testing.T) {
	r := newRepos(nil)
	commitInto(t, r.add("/acme/repo"))
	_, err := serve.UploadPack(context.Background(), &failingWriter{}, r, endpoint(t, "/acme/repo"))
	require.ErrorContains(t, err, "gone")
}

func keyPair(t *testing.T) (string, gossh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := gossh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	signer, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(block)), signer.PublicKey()
}

func listen(t *testing.T, r serve.Repositories) (*serve.SSH, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s, err := serve.ServeSSH(ln, r)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	return s, ln.Addr().String()
}

func TestOverSSHAKeyReadsWhatTheHostSays(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	reader, pub := keyPair(t)
	stranger, _ := keyPair(t)
	r := newRepos(pub)
	commitInto(t, r.add("/acme/pay.git"))
	commitInto(t, r.add("/acme/private.git"))
	s, addr := listen(t, r)
	pinned := []gossh.PublicKey{s.HostKey()}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	clone := func(path, key string) error {
		_, err := git.New(ctx, git.URL("ssh://git@"+addr+path), git.Root(filepath.Join(t.TempDir(), "c")),
			git.Branch("main"), git.Output(io.Discard), git.SSHKeyAs("git", key, pinned))
		return err
	}

	refs, err := git.ListRemote(ctx, git.URL("ssh://git@"+addr+"/acme/pay.git"), git.SSHKeyAs("git", reader, pinned))
	require.NoError(t, err)
	require.NotEmpty(t, refs)
	require.Equal(t, 0, s.Packs(), "a listing is no pack")

	require.NoError(t, clone("/acme/pay.git", reader))
	require.Equal(t, 1, s.Packs())

	require.Error(t, clone("/acme/pay.git", stranger), "a key the host does not admit")
	require.Error(t, clone("/acme/private.git", reader), "a repository the key may not read")
	require.Error(t, clone("/acme/none.git", reader), "a repository the host does not hold")
	require.Equal(t, 1, s.Packs(), "no refusal read a pack")

	for _, path := range []string{"/acme/private.git", "/acme/none.git"} {
		_, err = git.ListRemote(ctx, git.URL("ssh://git@"+addr+path), git.SSHKeyAs("git", reader, pinned))
		require.ErrorIs(t, err, transport.ErrRepositoryNotFound, "a repository the key may not read is not found, as one that is not there: %s", path)
	}
}

func dial(t *testing.T, addr string, host gossh.PublicKey) *gossh.Client {
	t.Helper()
	key, _ := keyPair(t)
	signer, err := gossh.ParsePrivateKey([]byte(key))
	require.NoError(t, err)
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            "git",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.FixedHostKey(host),
		Timeout:         10 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// execRequest is an ssh exec request's payload.
type execRequest struct{ Command string }

func TestOverSSHOnlyUploadPackIsAnswered(t *testing.T) {
	r := newRepos(nil)
	commitInto(t, r.add("/x/y.git"))
	s, addr := listen(t, r)
	c := dial(t, addr, s.HostKey())

	_, _, err := c.OpenChannel("direct-tcpip", nil)
	require.ErrorContains(t, err, "session only")

	ask := func(kind string, payload []byte) bool {
		ch, reqs, err := c.OpenChannel("session", nil)
		require.NoError(t, err)
		defer ch.Close()
		go gossh.DiscardRequests(reqs)
		ok, err := ch.SendRequest(kind, true, payload)
		require.NoError(t, err)
		return ok
	}
	require.False(t, ask("shell", nil), "a shell was granted")
	require.False(t, ask("exec", []byte{0xff}), "a malformed exec was granted")
	require.False(t, ask("exec", gossh.Marshal(execRequest{"git-receive-pack '/x/y.git'"})), "a push was granted")
	require.False(t, ask("exec", gossh.Marshal(execRequest{"rm -rf /"})), "a command was granted")
	require.Equal(t, 0, s.Packs())

	sess, err := c.NewSession()
	require.NoError(t, err)
	defer sess.Close()
	var stderr strings.Builder
	sess.Stderr = &stderr
	err = sess.Run("git-upload-pack '/no/such.git'")
	var exit *gossh.ExitError
	require.ErrorAs(t, err, &exit)
	require.Equal(t, 1, exit.ExitStatus())
	require.Contains(t, stderr.String(), "Repository not found.", "in the words git clients know")
}

func TestASessionStopsAtAClosedListener(t *testing.T) {
	r := newRepos(nil)
	s, addr := listen(t, r)
	require.NoError(t, s.Close())
	_, err := net.DialTimeout("tcp", addr, time.Second)
	require.Error(t, err)
}

func TestAConnectionThatIsNotSSHIsDropped(t *testing.T) {
	_, addr := listen(t, newRepos(nil))
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("GET / HTTP/1.1\r\n\r\n"))
	require.NoError(t, err)
	// An ssh server reads lines until a version line, so the client ends its side.
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(10*time.Second)))
	_, err = io.ReadAll(conn)
	require.NoError(t, err, "the server hung up")
}

// host is a smart-http git host over repos, recording what pushes updated.
type host struct {
	repos  *repos
	pushed []string
	errs   []error
}

func (h *host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path, op, ok := strings.Cut(r.URL.Path, ".git/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	ep, err := transport.NewEndpoint(path + ".git")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	service, advertise := op, op == "info/refs"
	if advertise {
		service = r.URL.Query().Get("service")
	}
	cmds, err := serve.HTTP(r.Context(), w, r.Body, h.repos, ep, service, advertise)
	if err != nil {
		h.errs = append(h.errs, err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for _, c := range cmds {
		h.pushed = append(h.pushed, c.Name.String())
	}
}

func TestOverHTTPAPushLandsAndIsFetched(t *testing.T) {
	r := newRepos(nil)
	empty := r.add("/acme/web.git")
	h := &host{repos: r}
	srv := httptest.NewServer(h)
	defer srv.Close()

	local := memory.NewStorage()
	commitInto(t, local)
	repo, err := gogit.Open(local, nil)
	require.NoError(t, err)
	_, err = repo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{srv.URL + "/acme/web.git"}})
	require.NoError(t, err)
	require.NoError(t, repo.Push(&gogit.PushOptions{
		RefSpecs: []gitconfig.RefSpec{"refs/heads/main:refs/heads/main"},
	}), "an empty repository advertises, and takes a push")
	require.Equal(t, []string{"refs/heads/main"}, h.pushed)
	_, err = empty.Reference(plumbing.NewBranchReferenceName("main"))
	require.NoError(t, err)

	root := filepath.Join(t.TempDir(), "clone")
	_, err = gogit.PlainClone(root, false, &gogit.CloneOptions{URL: srv.URL + "/acme/web.git", ReferenceName: "refs/heads/main"})
	require.NoError(t, err)
	body, err := os.ReadFile(filepath.Join(root, "README"))
	require.NoError(t, err)
	require.Equal(t, "hi", string(body))
	require.Empty(t, h.errs)
}

func TestOverHTTPWhatCannotBeServedIsAnError(t *testing.T) {
	r := newRepos(nil)
	commitInto(t, r.add("/acme/web.git"))
	ctx := context.Background()
	ep := endpoint(t, "/acme/web.git")
	none := endpoint(t, "/no/such.git")

	_, err := serve.HTTP(ctx, httptest.NewRecorder(), nil, r, ep, "git-shell", true)
	require.ErrorContains(t, err, "not a git service")

	for _, service := range []string{transport.UploadPackServiceName, transport.ReceivePackServiceName} {
		_, err = serve.HTTP(ctx, httptest.NewRecorder(), nil, r, none, service, true)
		require.ErrorIs(t, err, transport.ErrRepositoryNotFound, service)
		_, err = serve.HTTP(ctx, httptest.NewRecorder(), strings.NewReader("zzzz"), r, ep, service, false)
		require.Error(t, err, service)
	}
	_, err = serve.HTTP(ctx, httptest.NewRecorder(), nil, r, none, transport.UploadPackServiceName, true)
	require.ErrorIs(t, err, transport.ErrRepositoryNotFound)

	unknown := plumbing.NewHash(strings.Repeat("ab", 20))
	_, err = serve.HTTP(ctx, httptest.NewRecorder(), bytes.NewReader(append(wants(t, unknown).data, pkts(t, func(e *pktline.Encoder) error { return e.Encodef("done\n") })...)), r, ep, transport.UploadPackServiceName, false)
	require.Error(t, err, "a want of nothing held is no pack")
}

func TestOverHTTPARefusedPushIsAnsweredWithItsReport(t *testing.T) {
	r := newRepos(nil)
	head := commitInto(t, r.add("/acme/web.git"))

	// Creating a branch that already exists is refused by the server, after it
	// read the request: the answer is the report saying so, and nothing updated.
	req := packp.NewReferenceUpdateRequest()
	req.Capabilities.Set(capability.ReportStatus)
	req.Commands = []*packp.Command{{Name: plumbing.NewBranchReferenceName("main"), Old: plumbing.ZeroHash, New: head}}
	var body bytes.Buffer
	require.NoError(t, req.Encode(&body))

	w := httptest.NewRecorder()
	pushed, err := serve.HTTP(context.Background(), w, &body, r, endpoint(t, "/acme/web.git"), transport.ReceivePackServiceName, false)
	require.NoError(t, err)
	require.Empty(t, pushed)
	require.Equal(t, "application/x-git-receive-pack-result", w.Header().Get("Content-Type"))
	report := packp.NewReportStatus()
	require.NoError(t, report.Decode(w.Body))
	require.Error(t, report.Error())
}

func receive(t *testing.T, r *repos, caps []capability.Capability, cmds ...*packp.Command) (*httptest.ResponseRecorder, []*packp.Command, error) {
	t.Helper()
	req := packp.NewReferenceUpdateRequest()
	for _, c := range caps {
		require.NoError(t, req.Capabilities.Set(c))
	}
	req.Commands = cmds
	// The objects are already held, so the pack is empty.
	var pack bytes.Buffer
	_, err := packfile.NewEncoder(&pack, memory.NewStorage(), false).Encode(nil, 0)
	require.NoError(t, err)
	req.Packfile = io.NopCloser(&pack)
	var body bytes.Buffer
	require.NoError(t, req.Encode(&body))
	w := httptest.NewRecorder()
	pushed, err := serve.HTTP(context.Background(), w, &body, r, endpoint(t, "/acme/web.git"), transport.ReceivePackServiceName, false)
	return w, pushed, err
}

func TestOverHTTPAPushWithNoReportIsAnsweredWithNone(t *testing.T) {
	r := newRepos(nil)
	head := commitInto(t, r.add("/acme/web.git"))
	topic := plumbing.NewBranchReferenceName("topic")

	w, pushed, err := receive(t, r, nil, &packp.Command{Name: topic, Old: plumbing.ZeroHash, New: head})
	require.NoError(t, err)
	require.Len(t, pushed, 1, "what a push updated is answered whether or not it asked for a report")
	require.Equal(t, topic, pushed[0].Name)
	require.Empty(t, w.Body.String())

	_, pushed, err = receive(t, r, nil, &packp.Command{Name: topic, Old: plumbing.ZeroHash, New: head})
	require.Error(t, err, "a refusal with no report to carry it is an error")
	require.Empty(t, pushed)

	_, _, err = receive(t, r, []capability.Capability{capability.Shallow}, &packp.Command{Name: topic, Old: head, New: head})
	require.Error(t, err, "a capability the server does not offer")
}
