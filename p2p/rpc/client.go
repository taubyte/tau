package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"

	"connectrpc.com/connect"
	gostream "github.com/libp2p/go-libp2p-gostream"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	msmux "github.com/multiformats/go-multistream"
	"golang.org/x/net/http2"
)

// Client is the pair a generated connect client is built from: an
// *http.Client that reaches exactly one peer on exactly one protocol, and the
// base URL to address it by.
//
//	c, err := connect.NewClient(h, pid, "/tau/manifests/v1")
//	manifests := manifestsv1connect.NewManifestsServiceClient(c.HTTP(), c.URL())
//
// One Client holds one libp2p stream and multiplexes every call over it, the
// way HTTP/2 is meant to be used. Opening a second Client to the same peer
// opens a second stream.
type Client struct {
	transport *http.Transport
	http      *http.Client
	url       string
}

// NewClient prepares calls to p on protocol id. Nothing is dialled until the
// first call, and that call's context governs the dial.
func NewClient(h host.Host, p peer.ID, id protocol.ID) (*Client, error) {
	if h == nil {
		return nil, errors.New("no host to dial from")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if id == "" {
		return nil, errors.New("no protocol to dial")
	}

	t := &http.Transport{
		// The address net/http would dial is a peer id, not a host:port.
		// gostream takes it from the closure instead, so the address the
		// transport passes in is ignored, and a proxy has nothing to say
		// about it.
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if self, ok := h.(*selfHost); ok && p == h.ID() {
				return self.dial(ctx, id)
			}
			conn, err := gostream.Dial(ctx, h, p, id)
			switch {
			case err == nil:
				return &stream{Conn: conn}, nil
			case ctx.Err() == nil:
				return nil, unreached{err}
			}
			return nil, err
		},
		Protocols: h2(),
	}

	return &Client{
		transport: t,
		// No Timeout: it would cap a stream's whole lifetime, and a
		// server-streaming call is meant to outlive any such number. Callers
		// bound a call with its context.
		http: &http.Client{Transport: refusals{t}},
		// The peer id is the authority. It is not resolved or dialled — the
		// transport already knows where it is going — but it makes the
		// :authority header say who the call was addressed to.
		url: "http://" + p.String(),
	}, nil
}

// HTTP is the connect.HTTPClient a generated client takes.
func (c *Client) HTTP() *http.Client { return c.http }

// URL is the base URL a generated client takes.
func (c *Client) URL() string { return c.url }

// Close drops the stream. Calls after it open a new one.
func (c *Client) Close() { c.transport.CloseIdleConnections() }

// stream is a dialled stream that remembers whether its peer refused it. A peer
// listed as serving the protocol is handed the stream before it answers, so one
// that does not serve it refuses on the first read, after the dial.
type stream struct {
	net.Conn
	refused atomic.Bool
}

// negotiationFailed is the reset a peer that does not serve the protocol answers
// with, which can arrive before its refusal does.
var negotiationFailed = &network.StreamError{ErrorCode: network.StreamProtocolNegotiationFailed, Remote: true}

func (s *stream) Read(b []byte) (int, error) {
	n, err := s.Conn.Read(b)
	s.saw(err)
	return n, err
}

func (s *stream) Write(b []byte) (int, error) {
	n, err := s.Conn.Write(b)
	s.saw(err)
	return n, err
}

func (s *stream) saw(err error) {
	if Refused(err) {
		s.refused.Store(true)
	}
}

// Refused reports whether err, met reading or writing a stream to a peer, is the
// peer refusing the stream's protocol: what was written never reached the service.
// A peer listed as serving the protocol is handed the stream before it answers, so
// one that does not serve it refuses after the dial.
func Refused(err error) bool {
	return errors.Is(err, msmux.ErrNotSupported[protocol.ID]{}) || errors.Is(err, negotiationFailed)
}

// refusals takes a call carried on a stream its peer refused for one that never
// reached the service. HTTP/2 holds the stream by then, so the call fails on the
// refusal, or on a conn that closed before the call was sent.
//
// It also takes a call whose conn failed once its request was written for one whose
// answer was lost: before the answer's headers came, or while its body was read, a
// refusal's included. One lost before its headers is Unknown, as connect names one
// lost in its body: connect would name it Unavailable, which says the call did not
// run and is sent again.
type refusals struct{ *http.Transport }

func (t refusals) RoundTrip(r *http.Request) (*http.Response, error) {
	var on *stream
	var wrote atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:      func(c httptrace.GotConnInfo) { on, _ = c.Conn.(*stream); wrote.Store(false) },
		WroteRequest: func(w httptrace.WroteRequestInfo) { wrote.Store(w.Err == nil) },
	}
	ctx := r.Context()
	res, err := t.Transport.RoundTrip(r.WithContext(httptrace.WithClientTrace(ctx, trace)))
	switch {
	case err == nil:
		res.Body = &answer{ReadCloser: res.Body, ctx: ctx}
		if res.StatusCode != http.StatusOK && !streamed(r) {
			return refusal(res)
		}
		return res, nil
	case on != nil && on.refused.Load():
		return nil, unreached{err}
	case wrote.Load() && losing(ctx, err):
		return nil, connect.NewError(connect.CodeUnknown, lost{err})
	}
	return nil, err
}

// streamed reports whether r opens a connect stream, whose error answers come in its
// body under status 200, rather than a unary call's.
func streamed(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Content-Type"), "application/connect+")
}

// refusal reads a unary call's error answer whole before connect does. connect takes a
// body it cannot read for one that names no code and answers the bare status, so a
// body lost on the way back would leave no trace of the loss. It comes out lost, under
// the code connect gives the status.
func refusal(res *http.Response) (*http.Response, error) {
	body, err := io.ReadAll(res.Body)
	res.Body.Close()
	if Lost(err) {
		return nil, connect.NewError(statusCode(res.StatusCode), fmt.Errorf("%s: %w", res.Status, err))
	}
	var rest io.Reader = bytes.NewReader(body)
	if err != nil {
		rest = io.MultiReader(rest, failed{err})
	}
	res.Body = io.NopCloser(rest)
	return res, nil
}

// failed is a body's read that failed, read again.
type failed struct{ err error }

func (f failed) Read([]byte) (int, error) { return 0, f.err }

// statusCode is the code connect gives an error answer's HTTP status when its body
// names none. It mirrors connect v1.18.1 httpToCode.
func statusCode(status int) connect.Code {
	switch status {
	case http.StatusBadRequest:
		return connect.CodeInternal
	case http.StatusUnauthorized:
		return connect.CodeUnauthenticated
	case http.StatusForbidden:
		return connect.CodePermissionDenied
	case http.StatusNotFound:
		return connect.CodeUnimplemented
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return connect.CodeUnavailable
	}
	return connect.CodeUnknown
}

// answer is a response's body, whose read failing before its end is the answer lost.
type answer struct {
	io.ReadCloser
	ctx context.Context
}

func (a *answer) Read(b []byte) (int, error) {
	n, err := a.ReadCloser.Read(b)
	if err != nil && !errors.Is(err, io.EOF) && losing(a.ctx, err) {
		err = lost{err}
	}
	return n, err
}

// losing reports whether err, met on a call ctx still waits for, is the conn under it
// failing. A stream error is HTTP/2's word on the one call, which connect names, and
// one met once the caller has gone is the caller's.
func losing(ctx context.Context, err error) bool {
	return ctx.Err() == nil && !Unreached(err) && !errors.As(err, new(http2.StreamError))
}
