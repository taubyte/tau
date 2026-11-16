// Package serve is a git host's protocol side: go-git's own server answering
// fetches over ssh and fetches and pushes over smart http, for the repositories a
// host holds. Who may reach which repository is the host's to say, through
// Repositories.
package serve

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	gossh "golang.org/x/crypto/ssh"
)

// Repositories is a host's repositories as its ssh side reaches them: the
// stores, which keys get in at all, and the repository a path names for a key.
type Repositories interface {
	server.Loader
	// Admits is whether key may open a session.
	Admits(key gossh.PublicKey) bool
	// Reads is the endpoint path names when key may read it, or why it may not.
	Reads(path string, key gossh.PublicKey) (*transport.Endpoint, error)
}

// SSH is a git host on a listener: an ssh server with a host key of its own,
// answering git-upload-pack and refusing everything else, pushes included.
type SSH struct {
	ln    net.Listener
	host  gossh.Signer
	repos Repositories
	packs atomic.Int64
}

const keyExtension = "serve-public-key"

var errRefused = errors.New("serve: this key may not open a session here")

// notFound is what a git host says of a repository a key may not read, whether or
// not it is there: GitHub's words, which git clients know as not found.
const notFound = "ERROR: Repository not found."

// ServeSSH serves repos over ssh on ln until Close.
func ServeSSH(ln net.Listener, repos Repositories) (*SSH, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		return nil, err
	}
	s := &SSH{ln: ln, host: signer, repos: repos}
	config := &gossh.ServerConfig{
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			if !repos.Admits(key) {
				return nil, errRefused
			}
			return &gossh.Permissions{Extensions: map[string]string{keyExtension: string(key.Marshal())}}, nil
		},
	}
	config.AddHostKey(signer)
	go s.accept(config)
	return s, nil
}

// HostKey is the key this host answers with, which a clone pins.
func (s *SSH) HostKey() gossh.PublicKey { return s.host.PublicKey() }

// Packs is how many fetches were answered with a pack: what proves a refused
// clone read nothing, whatever the client did after.
func (s *SSH) Packs() int { return int(s.packs.Load()) }

// Close stops accepting connections.
func (s *SSH) Close() error { return s.ln.Close() }

func (s *SSH) accept(config *gossh.ServerConfig) {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn, config)
	}
}

func (s *SSH) handle(nc net.Conn, config *gossh.ServerConfig) {
	defer nc.Close()
	conn, chans, reqs, err := gossh.NewServerConn(nc, config)
	if err != nil {
		return
	}
	defer conn.Close()
	go gossh.DiscardRequests(reqs)
	key, err := gossh.ParsePublicKey([]byte(conn.Permissions.Extensions[keyExtension]))
	if err != nil {
		return
	}
	for nch := range chans {
		if nch.ChannelType() != "session" {
			nch.Reject(gossh.UnknownChannelType, "session only")
			continue
		}
		ch, creqs, err := nch.Accept()
		if err != nil {
			continue
		}
		go s.session(ch, creqs, key)
	}
}

// execRequest is an ssh exec request's payload.
type execRequest struct{ Command string }

// exitStatus is an ssh exit-status request's payload.
type exitStatus struct{ Status uint32 }

// session answers one exec, of git-upload-pack and nothing else.
func (s *SSH) session(ch gossh.Channel, reqs <-chan *gossh.Request, key gossh.PublicKey) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			req.Reply(false, nil)
			continue
		}
		var cmd execRequest
		if err := gossh.Unmarshal(req.Payload, &cmd); err != nil {
			req.Reply(false, nil)
			return
		}
		service, arg, _ := strings.Cut(cmd.Command, " ")
		if service != transport.UploadPackServiceName {
			req.Reply(false, nil)
			return
		}
		req.Reply(true, nil)
		status := uint32(0)
		if err := s.uploadPack(ch, strings.Trim(arg, "'"), key); err != nil {
			fmt.Fprintln(ch.Stderr(), err)
			status = 1
		}
		ch.SendRequest("exit-status", false, gossh.Marshal(exitStatus{status}))
		return
	}
}

func (s *SSH) uploadPack(ch io.ReadWriter, path string, key gossh.PublicKey) error {
	ep, err := s.repos.Reads(path, key)
	if err != nil {
		return errors.New(notFound)
	}
	packed, err := UploadPack(context.Background(), ch, s.repos, ep)
	if packed {
		s.packs.Add(1)
	}
	if errors.Is(err, transport.ErrRepositoryNotFound) {
		return errors.New(notFound)
	}
	return err
}

// UploadPack answers one fetch over rw the way git's own transports do over
// stdio: an advertisement, then, unless the client only listed the refs, the
// pack it wants. packed is whether a pack was sent.
func UploadPack(ctx context.Context, rw io.ReadWriter, loader server.Loader, ep *transport.Endpoint) (packed bool, err error) {
	sess, err := server.NewServer(loader).NewUploadPackSession(ep, nil)
	if err != nil {
		return false, err
	}
	defer sess.Close()
	refs, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		return false, err
	}
	if err := refs.Encode(rw); err != nil {
		return false, err
	}
	in := bufio.NewReader(rw)
	head, err := in.Peek(4)
	if errors.Is(err, io.EOF) || (err == nil && bytes.Equal(head, pktline.FlushPkt)) {
		// An ls-remote: the refs were all it asked for.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	req := packp.NewUploadPackRequest()
	if err := req.Decode(in); err != nil {
		return false, err
	}
	// Decode stops at the wants. The client then writes its haves and done and
	// closes its input, and fails the fetch with EOF if this side hung up first,
	// so the answer waits for that close. The haves are dropped: the pack is still
	// everything wanted.
	if _, err := io.Copy(io.Discard, in); err != nil {
		return false, err
	}
	resp, err := sess.UploadPack(ctx, req)
	if err != nil {
		return false, err
	}
	return true, resp.Encode(rw)
}

// HTTP answers one smart-http request for ep, of service: its advertisement
// when advertise, else the exchange read from body. It answers what a push
// updated, for a host that makes the first branch pushed its default.
func HTTP(ctx context.Context, w http.ResponseWriter, body io.Reader, loader server.Loader, ep *transport.Endpoint, service string, advertise bool) ([]*packp.Command, error) {
	srv := server.NewServer(loader)
	if service == transport.UploadPackServiceName {
		sess, err := srv.NewUploadPackSession(ep, nil)
		if err != nil {
			return nil, err
		}
		defer sess.Close()
		if advertise {
			return nil, advertiseRefs(ctx, w, sess, service)
		}
		req := packp.NewUploadPackRequest()
		if err := req.Decode(body); err != nil {
			return nil, err
		}
		resp, err := sess.UploadPack(ctx, req)
		if err != nil {
			return nil, err
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		return nil, resp.Encode(w)
	}
	if service != transport.ReceivePackServiceName {
		return nil, fmt.Errorf("serve: %q is not a git service", service)
	}
	sess, err := srv.NewReceivePackSession(ep, nil)
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	if advertise {
		return nil, advertiseRefs(ctx, w, sess, service)
	}
	req := packp.NewReferenceUpdateRequest()
	if err := req.Decode(body); err != nil {
		return nil, err
	}
	// A report is sent only to a client that asked for one.
	report, err := sess.ReceivePack(ctx, req)
	if err != nil && report == nil {
		return nil, err
	}
	w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
	if err != nil {
		// The report is the answer: it carries the failure to the client.
		return nil, report.Encode(w)
	}
	if report != nil {
		if err := report.Encode(w); err != nil {
			return nil, err
		}
	}
	return req.Commands, nil
}

func advertiseRefs(ctx context.Context, w http.ResponseWriter, sess transport.Session, service string) error {
	refs, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		return err
	}
	refs.Prefix = [][]byte{[]byte("# service=" + service), pktline.Flush}
	w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
	w.Header().Set("Cache-Control", "no-cache")
	return refs.Encode(w)
}
