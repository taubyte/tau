package proxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"io"
	"maps"
	"net"
	smtpclient "net/smtp"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

const startTLS = "tls:\n    mode: starttls\n    default: given\n"

// upgrading is a starttls proxy, served on its generated name with the certificate
// cm serves it with, for one service whose workload speaks as it does.
type upgrading struct {
	s    *proxied
	sock Socket
	name string
	pool *x509.CertPool
	w    *workers
	said *warnings
}

func upgradingFor(t *testing.T, service string, speaks workload) upgrading {
	t.Helper()
	res := &declared{service: service, routing: forwarding, tls: startTLS}
	name := generatedName(t, res)
	w := &workers{speaks: speaks}
	c := newCloud(t, res, w)
	pool := c.certifying(t, name)
	s, said := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	return upgrading{s: s, sock: socketOf(t, s, pgwire()), name: name, pool: pool, w: w, said: said}
}

// converse is talk carried intact once through the proxy, each run starting with
// nothing said to the operator and no workload reached.
func (u upgrading) converse(t *testing.T, talk func(t tb)) {
	t.Helper()
	u.s.converse(t, talk, u.w, u.said)
}

func (u upgrading) addr() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(int(u.sock.Port)))
}

func (u upgrading) dial(t tb) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", u.addr(), 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second))
	return c
}

func (u upgrading) client() *tls.Config {
	return &tls.Config{RootCAs: u.pool, ServerName: u.name, MinVersion: tls.VersionTLS12}
}

// secured is the handshake over c, as a client past the opening starts it.
func (u upgrading) secured(t tb, c net.Conn) *tls.Conn {
	t.Helper()
	tc := tls.Client(c, u.client())
	alive(t, tc.HandshakeContext(t.Context()))
	return tc
}

// unreached says the workload was never dialled, and the operator was told why.
func (u upgrading) unreached(t *testing.T, says string) {
	t.Helper()
	require.Eventually(t, func() bool { return u.said.told(says) }, 5*time.Second, 10*time.Millisecond,
		"the operator is told %q: %s", says, u.said.all())
	at, _ := u.w.asked()
	require.Empty(t, at.Name, "and no workload was reached")
}

func line(t tb, tp *textproto.Conn) string {
	t.Helper()
	l, err := tp.ReadLine()
	alive(t, err)
	return l
}

func closed(t tb, c net.Conn) {
	t.Helper()
	rest, err := io.ReadAll(c)
	require.True(t, err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || strings.Contains(err.Error(), "reset"), "%v", err)
	require.Empty(t, rest)
}

func TestTheProxySpeaksEveryOpeningTheSchemaAllows(t *testing.T) {
	require.ElementsMatch(t, schema.StartTLSServices, slices.Collect(maps.Keys(openings)))
}

// smtpServer greets in two lines and answers EHLO with an extension the proxy's own
// opening never offers, so a client seeing it is talking to the workload.
type smtpServer struct{ greeting string }

func (s smtpServer) serve(c net.Conn) {
	greeting := s.greeting
	if greeting == "" {
		greeting = "220-workload\r\n220 workload ESMTP\r\n"
	}
	io.WriteString(c, greeting)
	r := bufio.NewReader(c)
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return
		}
		verb, _, _ := strings.Cut(strings.TrimSpace(l), " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			io.WriteString(c, "250-workload\r\n250 AUTH PLAIN\r\n")
		case "QUIT":
			io.WriteString(c, "221 bye\r\n")
			return
		default:
			io.WriteString(c, "250 workload saw "+verb+"\r\n")
		}
	}
}

func TestAnSMTPClientUpgradesAndReachesTheWorkload(t *testing.T) {
	for _, service := range []string{"smtp", "submission"} {
		t.Run(service, func(t *testing.T) {
			u := upgradingFor(t, service, smtpServer{})
			u.converse(t, func(t tb) {
				c, err := smtpclient.NewClient(u.dial(t), u.name)
				alive(t, err)
				alive(t, c.Hello("client.test"))
				ok, _ := c.Extension("STARTTLS")
				require.True(t, ok)
				ok, _ = c.Extension("AUTH")
				require.False(t, ok, "in the clear the proxy offers nothing but the upgrade")

				alive(t, c.StartTLS(u.client()))
				ok, _ = c.Extension("AUTH")
				require.True(t, ok, "past the upgrade, EHLO is the workload's and its greeting was never seen")
				alive(t, c.Noop())
				alive(t, c.Quit())
			})
		})
	}
}

func TestAnSMTPOpeningAnswersOnlyWhatPrecedesTheUpgrade(t *testing.T) {
	u := upgradingFor(t, "smtp", smtpServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		tp := textproto.NewConn(c)
		require.Equal(t, "220 "+u.name+" ESMTP", line(t, tp))
		for _, exchange := range [][2]string{
			{"HELO client.test", "250 " + u.name},
			{"NOOP", "250 2.0.0 OK"},
			{"RSET", "250 2.0.0 OK"},
			{"STARTTLS now", "501 5.5.4 STARTTLS takes no argument"},
			{"MAIL FROM:<a@client.test>", "530 5.7.0 Must issue a STARTTLS command first"},
			{"QUIT", "221 2.0.0 Bye"},
		} {
			alive(t, tp.PrintfLine("%s", exchange[0]))
			require.Equal(t, exchange[1], line(t, tp))
		}
		closed(t, c)
	})
	u.unreached(t, "never asked for TLS")
}

func TestBytesSentAfterAskingForTLSEndTheConnection(t *testing.T) {
	u := upgradingFor(t, "smtp", smtpServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		tp := textproto.NewConn(c)
		line(t, tp)
		// THE INJECTION: plaintext riding behind STARTTLS would be read as the first
		// thing said over TLS by a server that kept its buffer.
		_, err := io.WriteString(c, "STARTTLS\r\nMAIL FROM:<forged@client.test>\r\n")
		alive(t, err)
		require.Equal(t, "220 2.0.0 Ready to start TLS", line(t, tp))
		closed(t, c)
	})
	u.unreached(t, "after asking for TLS")
}

func TestAnOpeningIsBoundedInTurnsAndLength(t *testing.T) {
	t.Run("turns", func(t *testing.T) {
		u := upgradingFor(t, "smtp", smtpServer{})
		u.converse(t, func(t tb) {
			c := u.dial(t)
			tp := textproto.NewConn(c)
			line(t, tp)
			for range openingTurns {
				alive(t, tp.PrintfLine("NOOP"))
				line(t, tp)
			}
			closed(t, c)
		})
		u.unreached(t, "never asked for TLS")
	})
	t.Run("length", func(t *testing.T) {
		u := upgradingFor(t, "smtp", smtpServer{})
		u.converse(t, func(t tb) {
			c := u.dial(t)
			line(t, textproto.NewConn(c))
			_, err := io.WriteString(c, "EHLO "+strings.Repeat("a", 2*lineLimit)+"\r\n")
			alive(t, err)
			closed(t, c)
		})
		u.unreached(t, "buffer full")
	})
}

func TestAWorkloadGreetingAsNoSMTPServerDoesIsCutOff(t *testing.T) {
	u := upgradingFor(t, "smtp", smtpServer{greeting: "554 no service here\r\n"})
	u.converse(t, func(t tb) {
		c, err := smtpclient.NewClient(u.dial(t), u.name)
		alive(t, err)
		alive(t, c.Hello("client.test"))
		require.Error(t, c.StartTLS(u.client()), "the EHLO after the upgrade finds the connection gone")
	})
	require.Eventually(t, func() bool { return u.said.told("did not greet") }, 5*time.Second, 10*time.Millisecond, u.said.all())
}

// imapServer greets, then says one thing more in the same write, and answers each
// tagged command as its own.
type imapServer struct{}

func (imapServer) serve(c net.Conn) {
	io.WriteString(c, "* OK workload ready\r\n* workload says hello\r\n")
	r := bufio.NewReader(c)
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return
		}
		tag, rest, _ := strings.Cut(strings.TrimSpace(l), " ")
		io.WriteString(c, tag+" OK workload saw "+rest+"\r\n")
	}
}

func TestAnIMAPClientUpgradesAndReachesTheWorkload(t *testing.T) {
	u := upgradingFor(t, "imap", imapServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		tp := textproto.NewConn(c)
		require.Equal(t, "* OK [CAPABILITY IMAP4rev1 STARTTLS LOGINDISABLED] "+u.name+" ready", line(t, tp))
		for _, exchange := range [][]string{
			{"a1 CAPABILITY", "* CAPABILITY IMAP4rev1 STARTTLS LOGINDISABLED", "a1 OK CAPABILITY completed"},
			{"a2 NOOP", "a2 OK NOOP completed"},
			{"a3 LOGIN user secret", "a3 NO [PRIVACYREQUIRED] STARTTLS first"},
			{"a4 SELECT INBOX", "a4 BAD STARTTLS first"},
			{"a5", "* BAD a command is a tag and its name"},
			{"a6 STARTTLS", "a6 OK Begin TLS negotiation now"},
		} {
			alive(t, tp.PrintfLine("%s", exchange[0]))
			for _, want := range exchange[1:] {
				require.Equal(t, want, line(t, tp))
			}
		}

		over := textproto.NewConn(u.secured(t, c))
		alive(t, over.PrintfLine("a7 NOOP"))
		require.Equal(t, "* workload says hello", line(t, over), "what the workload said past its greeting still reaches the client")
		require.Equal(t, "a7 OK workload saw NOOP", line(t, over))
	})
}

func TestAnIMAPClientLoggingOutInTheClearReachesNothing(t *testing.T) {
	u := upgradingFor(t, "imap", imapServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		tp := textproto.NewConn(c)
		line(t, tp)
		alive(t, tp.PrintfLine("a1 LOGOUT"))
		require.Equal(t, "* BYE logging out", line(t, tp))
		require.Equal(t, "a1 OK LOGOUT completed", line(t, tp))
		closed(t, c)
	})
	u.unreached(t, "never asked for TLS")
}

// pop3Server greets and answers every command as its own.
type pop3Server struct{ greeting string }

func (s pop3Server) serve(c net.Conn) {
	greeting := s.greeting
	if greeting == "" {
		greeting = "+OK workload ready\r\n"
	}
	io.WriteString(c, greeting)
	r := bufio.NewReader(c)
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return
		}
		io.WriteString(c, "+OK workload saw "+strings.TrimSpace(l)+"\r\n")
	}
}

func TestAPOP3ClientUpgradesAndReachesTheWorkload(t *testing.T) {
	u := upgradingFor(t, "pop3", pop3Server{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		tp := textproto.NewConn(c)
		require.Equal(t, "+OK "+u.name+" ready", line(t, tp))
		alive(t, tp.PrintfLine("CAPA"))
		require.Equal(t, []string{"+OK capabilities follow", "STLS", "."}, []string{line(t, tp), line(t, tp), line(t, tp)})
		alive(t, tp.PrintfLine("USER someone"))
		require.Equal(t, "-ERR STLS first", line(t, tp))
		alive(t, tp.PrintfLine("STLS"))
		require.Equal(t, "+OK Begin TLS negotiation", line(t, tp))

		over := textproto.NewConn(u.secured(t, c))
		alive(t, over.PrintfLine("USER someone"))
		require.Equal(t, "+OK workload saw USER someone", line(t, over))
	})
}

func TestAPOP3ClientQuittingInTheClearReachesNothing(t *testing.T) {
	u := upgradingFor(t, "pop3", pop3Server{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		tp := textproto.NewConn(c)
		line(t, tp)
		alive(t, tp.PrintfLine("QUIT"))
		require.Equal(t, "+OK bye", line(t, tp))
		closed(t, c)
	})
	u.unreached(t, "never asked for TLS")
}

func TestAPOP3WorkloadRefusingItsGreetingIsCutOff(t *testing.T) {
	u := upgradingFor(t, "pop3", pop3Server{greeting: "-ERR busy\r\n"})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		tp := textproto.NewConn(c)
		line(t, tp)
		alive(t, tp.PrintfLine("STLS"))
		line(t, tp)
		over := u.secured(t, c)
		closed(t, over)
	})
	require.Eventually(t, func() bool { return u.said.told("did not greet") }, 5*time.Second, 10*time.Millisecond, u.said.all())
}

// pgServer is a database that trusts whoever connects, and reports its version.
type pgServer struct{}

const pgVersion = "16.0-workload"

func (pgServer) serve(c net.Conn) {
	b := pgproto3.NewBackend(c, c)
	m, err := b.ReceiveStartupMessage()
	if err != nil {
		return
	}
	if _, ok := m.(*pgproto3.StartupMessage); !ok {
		return
	}
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ParameterStatus{Name: "server_version", Value: pgVersion})
	b.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{1, 2, 3, 4}})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if err := b.Flush(); err != nil {
		return
	}
	for {
		m, err := b.Receive()
		if err != nil {
			return
		}
		if _, ok := m.(*pgproto3.Terminate); ok {
			return
		}
	}
}

func TestAPostgresClientAsksForTLSAndReachesTheWorkload(t *testing.T) {
	u := upgradingFor(t, "postgres", pgServer{})
	cfg, err := pgconn.ParseConfig("postgres://someone@" + u.addr() + "/shop?sslmode=require&connect_timeout=5")
	require.NoError(t, err)
	cfg.TLSConfig, cfg.Fallbacks = u.client(), nil

	u.converse(t, func(t tb) {
		conn, err := pgconn.ConnectConfig(t.Context(), cfg)
		alive(t, err)
		require.Equal(t, pgVersion, conn.ParameterStatus("server_version"))
		require.NoError(t, conn.Close(t.Context()))
	})
}

// gssAsk is a postgres client's ask for an encryption before its startup, and what
// the proxy answers it with.
type gssAsk struct {
	request pgproto3.FrontendMessage
	answer  byte
}

func TestAPostgresClientAskingForGSSFirstIsToldNoThenUpgrades(t *testing.T) {
	u := upgradingFor(t, "postgres", pgServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		answer := make([]byte, 1)
		for _, ask := range []gssAsk{{&pgproto3.GSSEncRequest{}, 'N'}, {&pgproto3.SSLRequest{}, 'S'}} {
			wire, err := ask.request.Encode(nil)
			require.NoError(t, err)
			_, err = c.Write(wire)
			alive(t, err)
			_, err = io.ReadFull(c, answer)
			alive(t, err)
			require.Equal(t, ask.answer, answer[0])
		}
		u.secured(t, c)
	})
}

func TestAPostgresClientStartingInTheClearIsRefusedAsTLSRequired(t *testing.T) {
	u := upgradingFor(t, "postgres", pgServer{})
	cfg, err := pgconn.ParseConfig("postgres://someone@" + u.addr() + "/shop?sslmode=disable&connect_timeout=5")
	require.NoError(t, err)

	u.converse(t, func(t tb) {
		_, err := pgconn.ConnectConfig(t.Context(), cfg)
		require.Error(t, err)
		var refused *pgconn.PgError
		if !errors.As(err, &refused) {
			hungUp(t, err)
		}
		require.Equal(t, "28000", refused.Code)
		require.Contains(t, refused.Message, "over TLS only")
	})
	u.unreached(t, "never asked for TLS")
}

// ldapServer answers every extended request with its own name in the diagnostic.
type ldapServer struct{}

const ldapWhoAmI = "1.3.6.1.4.1.4203.1.11.3"

func (ldapServer) serve(c net.Conn) {
	for {
		p, err := ber.ReadPacket(c)
		if err != nil || len(p.Children) < 1 {
			return
		}
		id, _ := p.Children[0].Value.(int64)
		c.Write(ldapAnswer(id, ldapSuccess, "workload", ldapWhoAmI))
	}
}

func ldapAsk(id int64, oid string) []byte {
	msg := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAPMessage")
	msg.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, "messageID"))
	op := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldapExtendedRequest, nil, "ExtendedRequest")
	op.AppendChild(ber.NewString(ber.ClassContext, ber.TypePrimitive, 0, oid, "requestName"))
	msg.AppendChild(op)
	return msg.Bytes()
}

// ldapAnswered is an extended response's message id, result, diagnostic and name.
type ldapAnswered struct {
	id      int64
	code    int64
	message string
	name    string
}

func ldapRead(t tb, r io.Reader) ldapAnswered {
	t.Helper()
	p, err := ber.ReadPacket(r)
	alive(t, err)
	require.Len(t, p.Children, 2)
	res := p.Children[1]
	require.Equal(t, ldapExtendedResponse, res.Tag)
	require.Len(t, res.Children, 4)
	id, _ := p.Children[0].Value.(int64)
	code, _ := res.Children[0].Value.(int64)
	return ldapAnswered{id: id, code: code, message: res.Children[2].Data.String(), name: res.Children[3].Data.String()}
}

func TestAnLDAPClientAsksForStartTLSAndReachesTheWorkload(t *testing.T) {
	u := upgradingFor(t, "ldap", ldapServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := c.Write(ldapAsk(1, ldapStartTLS))
		alive(t, err)
		require.Equal(t, ldapAnswered{id: 1, code: ldapSuccess, name: ldapStartTLS}, ldapRead(t, c))

		over := u.secured(t, c)
		_, err = over.Write(ldapAsk(2, ldapWhoAmI))
		alive(t, err)
		require.Equal(t, ldapAnswered{id: 2, code: ldapSuccess, message: "workload", name: ldapWhoAmI}, ldapRead(t, over))
	})
}

// Some clients write every length in four bytes, as BER allows and DER does not.
func TestAnLDAPRequestWithLongFormLengthsIsRead(t *testing.T) {
	u := upgradingFor(t, "ldap", ldapServer{})
	short := ldapAsk(7, ldapStartTLS)
	require.Less(t, int(short[1]), 0x80, "the encoder wrote the short form")
	long := append([]byte{short[0], 0x84, 0, 0, 0, short[1]}, short[2:]...)
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := c.Write(long)
		alive(t, err)
		require.Equal(t, ldapAnswered{id: 7, code: ldapSuccess, name: ldapStartTLS}, ldapRead(t, c))
		u.secured(t, c)
	})
}

func TestAnLDAPRequestInTheClearIsAnsweredWithADisconnection(t *testing.T) {
	u := upgradingFor(t, "ldap", ldapServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := c.Write(ldapAsk(3, ldapWhoAmI))
		alive(t, err)
		require.Equal(t, ldapAnswered{id: 0, code: ldapStrongerAuthRequired, message: "StartTLS first", name: ldapDisconnection}, ldapRead(t, c))
		closed(t, c)
	})
	u.unreached(t, "something else first")
}

// xmppServer answers a stream header with its own.
type xmppServer struct{}

func (xmppServer) serve(c net.Conn) {
	d := xml.NewDecoder(c)
	for {
		t, err := d.Token()
		if err != nil {
			return
		}
		if s, ok := t.(xml.StartElement); ok && s.Name.Local == "stream" {
			io.WriteString(c, "<stream:stream from='workload' id='w1' version='1.0' xmlns='jabber:client' xmlns:stream='"+xmppStreams+"'><stream:features/>")
		}
	}
}

const xmppOpen = "<?xml version='1.0'?><stream:stream to='chat.example.com' version='1.0' xmlns='jabber:client' xmlns:stream='" + xmppStreams + "'>"

func xmppNext(t tb, d *xml.Decoder) xml.StartElement {
	t.Helper()
	for {
		tok, err := d.Token()
		alive(t, err)
		if s, ok := tok.(xml.StartElement); ok {
			return s
		}
	}
}

func xmppAttr(s xml.StartElement, name string) string {
	for _, a := range s.Attr {
		if a.Name.Space == "" && a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func TestAnXMPPClientIsOfferedTLSAsRequiredAndReachesTheWorkload(t *testing.T) {
	u := upgradingFor(t, "xmpp", xmppServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := io.WriteString(c, xmppOpen)
		alive(t, err)

		d := xml.NewDecoder(c)
		stream := xmppNext(t, d)
		require.Equal(t, xml.Name{Space: xmppStreams, Local: "stream"}, stream.Name)
		require.Equal(t, "chat.example.com", xmppAttr(stream, "from"), "the stream is answered as the domain it was opened to")
		require.Equal(t, "features", xmppNext(t, d).Name.Local)
		require.Equal(t, xml.Name{Space: xmppTLS, Local: "starttls"}, xmppNext(t, d).Name)
		require.Equal(t, "required", xmppNext(t, d).Name.Local)

		_, err = io.WriteString(c, "<starttls xmlns='"+xmppTLS+"'/>")
		alive(t, err)
		require.Equal(t, xml.Name{Space: xmppTLS, Local: "proceed"}, xmppNext(t, d).Name)

		over := u.secured(t, c)
		_, err = io.WriteString(over, xmppOpen)
		alive(t, err)
		require.Equal(t, "workload", xmppAttr(xmppNext(t, xml.NewDecoder(over)), "from"), "the stream over TLS is the workload's")
	})
}

func TestAnXMPPClientSkippingTheUpgradeIsToldItViolatesPolicy(t *testing.T) {
	u := upgradingFor(t, "xmpp", xmppServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := io.WriteString(c, xmppOpen+"<auth xmlns='urn:ietf:params:xml:ns:xmpp-sasl' mechanism='PLAIN'/>")
		alive(t, err)
		body, err := io.ReadAll(c)
		require.True(t, err == nil || strings.Contains(err.Error(), "reset"), "%v", err)
		if len(body) == 0 {
			hungUp(t, errors.New("closed with nothing said"))
		}
		require.Contains(t, string(body), "<policy-violation")
	})
	u.unreached(t, "sent <auth> before <starttls/>")
}

func TestAnXMPPOpeningRefusesWhatIsNoStream(t *testing.T) {
	for name, sent := range map[string]string{
		"a DTD":     "<?xml version='1.0'?><!DOCTYPE stream>",
		"no stream": "<message/>",
	} {
		t.Run(name, func(t *testing.T) {
			u := upgradingFor(t, "xmpp", xmppServer{})
			u.converse(t, func(t tb) {
				c := u.dial(t)
				_, err := io.WriteString(c, sent)
				alive(t, err)
				closed(t, c)
			})
			u.unreached(t, "never asked for TLS")
		})
	}
}

type serviceOf string

func (s serviceOf) apply(p *pb.Proxy) { p.Service = string(s) }

// The compile refuses starttls on a service with no opening; a proxy handed one
// anyway refuses it at bind, naming the service.
func TestAStartTLSProxyForAServiceWithNoOpeningIsRefusedAtBind(t *testing.T) {
	s, _ := newCloud(t, unservable(), &workers{}).proxy(t, Config{CloudFqdn: "tau.example.io"})
	_, err := serving(t, s, pgwire())
	require.ErrorIs(t, err, ErrUnservable)
	require.ErrorContains(t, err, "upgrades http with STARTTLS")
	require.Empty(t, s.Serving())
}

// hangsUp is a workload that closes the connection without a word.
type hangsUp struct{}

func (hangsUp) serve(net.Conn) {}

func TestAWorkloadThatNeverGreetsIsCutOff(t *testing.T) {
	for service, ask := range map[string]string{"smtp": "STARTTLS", "imap": "a1 STARTTLS", "pop3": "STLS"} {
		t.Run(service, func(t *testing.T) {
			u := upgradingFor(t, service, hangsUp{})
			u.converse(t, func(t tb) {
				c := u.dial(t)
				tp := textproto.NewConn(c)
				line(t, tp)
				alive(t, tp.PrintfLine("%s", ask))
				line(t, tp)
				closed(t, u.secured(t, c))
			})
			require.Eventually(t, func() bool { return u.said.told("did not greet") }, 5*time.Second, 10*time.Millisecond, u.said.all())
		})
	}
}

func TestAPostgresClientToldNoToGSSThenStartingInTheClearIsRefused(t *testing.T) {
	u := upgradingFor(t, "postgres", pgServer{})
	gss, err := (&pgproto3.GSSEncRequest{}).Encode(nil)
	require.NoError(t, err)
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := c.Write(gss)
		alive(t, err)
		answer := make([]byte, 1)
		_, err = io.ReadFull(c, answer)
		alive(t, err)
		require.Equal(t, byte('N'), answer[0])

		f := pgproto3.NewFrontend(c, c)
		f.Send(&pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersionNumber, Parameters: map[string]string{"user": "someone"}})
		alive(t, f.Flush())
		m, err := f.Receive()
		alive(t, err)
		refused, ok := m.(*pgproto3.ErrorResponse)
		require.True(t, ok, "%T", m)
		require.Equal(t, "28000", refused.Code)
	})
	u.unreached(t, "never asked for TLS")
}

func TestAPostgresStartupNoServerWouldReadIsCutOff(t *testing.T) {
	u := upgradingFor(t, "postgres", pgServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := c.Write([]byte{0x7f, 0xff, 0xff, 0xff, 0, 3, 0, 0})
		alive(t, err)
		closed(t, c)
	})
	u.unreached(t, "never asked for TLS")
}

func TestAnLDAPMessageThatIsNoRequestIsAnsweredWithADisconnection(t *testing.T) {
	u := upgradingFor(t, "ldap", ldapServer{})
	msg := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAPMessage")
	msg.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, int64(4), "messageID"))
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := c.Write(msg.Bytes())
		alive(t, err)
		require.Equal(t, ldapAnswered{id: 0, code: ldapStrongerAuthRequired, message: "StartTLS first", name: ldapDisconnection}, ldapRead(t, c))
		closed(t, c)
	})
	u.unreached(t, "something else first")
}

func TestAnXMPPClientStallingBeforeItsStreamIsCutOff(t *testing.T) {
	u := upgradingFor(t, "xmpp", xmppServer{})
	u.converse(t, func(t tb) {
		c := u.dial(t)
		_, err := io.WriteString(c, "<?xml version='1.0'?>"+strings.Repeat("<!-- -->", openingTurns))
		alive(t, err)
		closed(t, c)
	})
	u.unreached(t, "never asked for TLS")
}

func TestAReplayedConnectionHalfClosesWhereItCan(t *testing.T) {
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	require.ErrorIs(t, replayed{Conn: a, r: bufio.NewReader(a)}.CloseWrite(), errors.ErrUnsupported)
}
