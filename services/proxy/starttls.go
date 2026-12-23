package proxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/taubyte/tau/pkg/specs"
)

// A starttls proxy speaks the cleartext opening of its service until the client asks
// for TLS, then answers the handshake as a terminating proxy does. Nothing the client
// says in the clear reaches the workload: the opening answers it, and refuses
// anything but the upgrade. The handshake is read off the socket itself, never the
// opening's buffer, so no byte sent in the clear is ever taken as one sent over TLS.
//
// Past the upgrade the client does not expect the server's greeting again, so the
// workload's own is read off before the connection is carried.

const (
	// openingTimeout bounds the cleartext opening, as Decide bounds a router: a client
	// sending nothing would hold the connection.
	openingTimeout = 30 * time.Second
	// openingLimit is how much the client may send in the clear.
	openingLimit = 16 << 10
	// openingTurns is how many commands it may send before it asks for TLS.
	openingTurns = 16
	// lineLimit is the longest line an opening reads, from the client or the workload.
	lineLimit = 1 << 10
)

var (
	// errNotUpgraded is a client that left, or kept talking in the clear, without
	// asking for TLS.
	errNotUpgraded = errors.New("proxy: the client never asked for TLS")

	// errPipelined is a client that sent more after asking for TLS, before its
	// handshake.
	errPipelined = errors.New("proxy: the client sent bytes in the clear after asking for TLS")

	// errGreeting is a workload whose greeting is not one its protocol opens with.
	errGreeting = errors.New("proxy: the workload did not greet as its protocol does")
)

// opening is the cleartext a protocol speaks before its client asks for TLS.
type opening interface {
	// upgrade answers the client until it asks for TLS, and tells it to start.
	upgrade(c *cleartext) error
	// greeted reads the workload's greeting, which a client past the opening does not
	// expect again.
	greeted(to *bufio.Reader) error
}

// openings is every service a starttls proxy speaks the opening of. submission is
// SMTP on the port mail is submitted to.
var openings = map[string]opening{
	"imap":       imap{},
	"ldap":       ldap{},
	"pop3":       pop3{},
	"postgres":   postgres{},
	"smtp":       smtp{},
	"submission": smtp{},
	"xmpp":       xmpp{},
}

// upgrade is how a starttls proxy turns a cleartext connection into a TLS one.
type upgrade struct {
	opening opening
	tls     *tls.Config
	host    string
}

// upgradeOf is how r upgrades its connections, or nil for one answering TLS from the
// first byte.
func upgradeOf(r specs.Resource, name string, cfg *tls.Config, host string) (*upgrade, error) {
	if specs.ReadProxy(r).Tls.Mode != specs.ProxyTlsModeStarttls {
		return nil, nil
	}
	service := protocolOf(r, name)
	o, ok := openings[service]
	if !ok {
		return nil, fmt.Errorf("%w: it upgrades %s with STARTTLS, whose opening a proxy does not speak", ErrUnservable, service)
	}
	if host == "" {
		host = name
	}
	return &upgrade{opening: o, tls: cfg, host: host}, nil
}

// of answers conn's opening and then its handshake.
func (u *upgrade) of(ctx context.Context, conn net.Conn) (*tls.Conn, error) {
	conn.SetDeadline(time.Now().Add(openingTimeout))
	c := &cleartext{r: bufio.NewReaderSize(&io.LimitedReader{R: conn, N: openingLimit}, lineLimit), w: conn, host: u.host}
	if err := u.opening.upgrade(c); err != nil {
		return nil, err
	}
	if c.r.Buffered() > 0 {
		return nil, errPipelined
	}
	conn.SetDeadline(time.Time{})

	handshake, cancel := context.WithTimeout(ctx, openingTimeout+certificateTimeout)
	defer cancel()
	tc := tls.Server(conn, u.tls)
	if err := tc.HandshakeContext(handshake); err != nil {
		return nil, err
	}
	return tc, nil
}

// greeted is to past the workload's greeting, with whatever was read beyond it.
func (u *upgrade) greeted(to net.Conn) (net.Conn, error) {
	to.SetReadDeadline(time.Now().Add(openingTimeout))
	defer to.SetReadDeadline(time.Time{})
	r := bufio.NewReaderSize(to, lineLimit)
	if err := u.opening.greeted(r); err != nil {
		return nil, err
	}
	if r.Buffered() == 0 {
		return to, nil
	}
	return replayed{Conn: to, r: r}, nil
}

// replayed is a connection some of whose bytes were already read into r.
type replayed struct {
	net.Conn
	r *bufio.Reader
}

func (c replayed) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite half-closes where the connection can, as watched does.
func (c replayed) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return errors.ErrUnsupported
}

// cleartext is the client before TLS: what it sends, read within the opening's
// budget, and where the opening answers.
type cleartext struct {
	r    *bufio.Reader
	w    io.Writer
	host string
}

// line is the client's next line without its ending.
func (c *cleartext) line() (string, error) {
	l, err := lineOf(c.r)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNotUpgraded, err)
	}
	return l, nil
}

// say writes each line, ended as these protocols end theirs.
func (c *cleartext) say(lines ...string) error {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteString("\r\n")
	}
	_, err := io.WriteString(c.w, b.String())
	return err
}

// lineOf is r's next line without its ending; one longer than r's buffer is refused.
func lineOf(r *bufio.Reader) (string, error) {
	b, err := r.ReadSlice('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(b), "\r\n"), nil
}

// greetedWith reads a one-line greeting, which must start with prefix.
func greetedWith(to *bufio.Reader, prefix string) error {
	l, err := lineOf(to)
	if err != nil {
		return fmt.Errorf("%w: %w", errGreeting, err)
	}
	if !strings.HasPrefix(strings.ToUpper(l), prefix) {
		return fmt.Errorf("%w: %q", errGreeting, l)
	}
	return nil
}

// smtp is RFC 3207's: the client asks with STARTTLS, and every command but EHLO,
// HELO, NOOP, RSET and QUIT is refused until it has.
type smtp struct{}

func (smtp) upgrade(c *cleartext) error {
	if err := c.say("220 " + c.host + " ESMTP"); err != nil {
		return err
	}
	for range openingTurns {
		l, err := c.line()
		if err != nil {
			return err
		}
		verb, arg, _ := strings.Cut(l, " ")
		switch strings.ToUpper(verb) {
		case "EHLO":
			err = c.say("250-"+c.host, "250 STARTTLS")
		case "HELO":
			err = c.say("250 " + c.host)
		case "STARTTLS":
			if arg != "" {
				err = c.say("501 5.5.4 STARTTLS takes no argument")
				break
			}
			return c.say("220 2.0.0 Ready to start TLS")
		case "NOOP", "RSET":
			err = c.say("250 2.0.0 OK")
		case "QUIT":
			c.say("221 2.0.0 Bye")
			return errNotUpgraded
		default:
			err = c.say("530 5.7.0 Must issue a STARTTLS command first")
		}
		if err != nil {
			return err
		}
	}
	return errNotUpgraded
}

// greeted reads the workload's 220, on one line or several.
func (smtp) greeted(to *bufio.Reader) error {
	for range openingTurns {
		l, err := lineOf(to)
		if err != nil {
			return fmt.Errorf("%w: %w", errGreeting, err)
		}
		if !strings.HasPrefix(l, "220") {
			return fmt.Errorf("%w: %q", errGreeting, l)
		}
		if len(l) == 3 || l[3] != '-' {
			return nil
		}
	}
	return fmt.Errorf("%w: it never ended", errGreeting)
}

// imap is RFC 9051's: the client asks with STARTTLS, and LOGIN is disabled until it
// has.
type imap struct{}

const imapCapabilities = "IMAP4rev1 STARTTLS LOGINDISABLED"

func (imap) upgrade(c *cleartext) error {
	if err := c.say("* OK [CAPABILITY " + imapCapabilities + "] " + c.host + " ready"); err != nil {
		return err
	}
	for range openingTurns {
		l, err := c.line()
		if err != nil {
			return err
		}
		tag, rest, _ := strings.Cut(l, " ")
		command, _, _ := strings.Cut(rest, " ")
		switch strings.ToUpper(command) {
		case "":
			err = c.say("* BAD a command is a tag and its name")
		case "CAPABILITY":
			err = c.say("* CAPABILITY "+imapCapabilities, tag+" OK CAPABILITY completed")
		case "NOOP":
			err = c.say(tag + " OK NOOP completed")
		case "STARTTLS":
			return c.say(tag + " OK Begin TLS negotiation now")
		case "LOGOUT":
			c.say("* BYE logging out", tag+" OK LOGOUT completed")
			return errNotUpgraded
		case "LOGIN", "AUTHENTICATE":
			err = c.say(tag + " NO [PRIVACYREQUIRED] STARTTLS first")
		default:
			err = c.say(tag + " BAD STARTTLS first")
		}
		if err != nil {
			return err
		}
	}
	return errNotUpgraded
}

func (imap) greeted(to *bufio.Reader) error { return greetedWith(to, "* OK") }

// pop3 is RFC 2595's: the client asks with STLS.
type pop3 struct{}

func (pop3) upgrade(c *cleartext) error {
	if err := c.say("+OK " + c.host + " ready"); err != nil {
		return err
	}
	for range openingTurns {
		l, err := c.line()
		if err != nil {
			return err
		}
		verb, _, _ := strings.Cut(l, " ")
		switch strings.ToUpper(verb) {
		case "CAPA":
			err = c.say("+OK capabilities follow", "STLS", ".")
		case "STLS":
			return c.say("+OK Begin TLS negotiation")
		case "QUIT":
			c.say("+OK bye")
			return errNotUpgraded
		default:
			err = c.say("-ERR STLS first")
		}
		if err != nil {
			return err
		}
	}
	return errNotUpgraded
}

func (pop3) greeted(to *bufio.Reader) error { return greetedWith(to, "+OK") }

// postgres is its protocol's: the client asks with an SSLRequest before its startup
// message, and is told 'S'. One asking for GSS encryption first is told 'N', and may
// then ask for TLS. One starting without TLS is refused as a server requiring it
// refuses.
type postgres struct{}

func (postgres) upgrade(c *cleartext) error {
	b := pgproto3.NewBackend(c.r, c.w)
	for range 2 {
		m, err := b.ReceiveStartupMessage()
		if err != nil {
			return fmt.Errorf("%w: %w", errNotUpgraded, err)
		}
		switch m.(type) {
		case *pgproto3.SSLRequest:
			_, err := c.w.Write([]byte{'S'})
			return err
		case *pgproto3.GSSEncRequest:
			if _, err := c.w.Write([]byte{'N'}); err != nil {
				return err
			}
			continue
		}
		break
	}
	b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "28000",
		Message: "this server takes connections over TLS only: connect with sslmode=require or stricter"})
	b.Flush()
	return errNotUpgraded
}

func (postgres) greeted(*bufio.Reader) error { return nil }

// ldap is RFC 4511's: the client asks with the StartTLS extended operation and is
// answered success. Anything else it asks first is answered with a notice of
// disconnection, since nothing is served in the clear.
type ldap struct{}

const (
	ldapStartTLS             = "1.3.6.1.4.1.1466.20037"
	ldapDisconnection        = "1.3.6.1.4.1.1466.20036"
	ldapExtendedRequest      = ber.Tag(23)
	ldapExtendedResponse     = ber.Tag(24)
	ldapResponseName         = ber.Tag(10)
	ldapSuccess              = 0
	ldapStrongerAuthRequired = 8
)

func (ldap) upgrade(c *cleartext) error {
	p, err := ber.ReadPacket(c.r)
	if err != nil {
		return fmt.Errorf("%w: %w", errNotUpgraded, err)
	}
	id, ok := startTLSAsked(p)
	if !ok {
		c.w.Write(ldapAnswer(0, ldapStrongerAuthRequired, "StartTLS first", ldapDisconnection))
		return fmt.Errorf("%w: it asked for something else first", errNotUpgraded)
	}
	_, err = c.w.Write(ldapAnswer(id, ldapSuccess, "", ldapStartTLS))
	return err
}

func (ldap) greeted(*bufio.Reader) error { return nil }

// startTLSAsked is the message id of p when it asks for StartTLS.
func startTLSAsked(p *ber.Packet) (int64, bool) {
	if len(p.Children) < 2 {
		return 0, false
	}
	id, ok := p.Children[0].Value.(int64)
	op := p.Children[1]
	if !ok || op.ClassType != ber.ClassApplication || op.Tag != ldapExtendedRequest || len(op.Children) == 0 {
		return 0, false
	}
	name := op.Children[0]
	return id, name.ClassType == ber.ClassContext && name.Tag == 0 && name.Data.String() == ldapStartTLS
}

// ldapAnswer is an extended response to message id.
func ldapAnswer(id int64, code int64, message, name string) []byte {
	msg := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAPMessage")
	msg.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, "messageID"))
	res := ber.Encode(ber.ClassApplication, ber.TypeConstructed, ldapExtendedResponse, nil, "ExtendedResponse")
	res.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, code, "resultCode"))
	res.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	res.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, message, "diagnosticMessage"))
	res.AppendChild(ber.NewString(ber.ClassContext, ber.TypePrimitive, ldapResponseName, name, "responseName"))
	msg.AppendChild(res)
	return msg.Bytes()
}

// xmpp is RFC 6120's: the client opens a stream, is offered STARTTLS as required,
// asks with <starttls/> and is told to proceed. Over TLS it opens a new stream, which
// the workload answers as its first.
type xmpp struct{}

const (
	xmppStreams = "http://etherx.jabber.org/streams"
	xmppTLS     = "urn:ietf:params:xml:ns:xmpp-tls"
)

func (xmpp) upgrade(c *cleartext) error {
	d := xml.NewDecoder(c.r)
	header, err := xmppElement(d)
	if err != nil {
		return err
	}
	if header.Name.Space != xmppStreams || header.Name.Local != "stream" {
		return fmt.Errorf("%w: it opened no stream", errNotUpgraded)
	}
	from, content := c.host, "jabber:client"
	for _, a := range header.Attr {
		switch {
		case a.Name.Space == "" && a.Name.Local == "to" && a.Value != "":
			from = a.Value
		case a.Name.Space == "" && a.Name.Local == "xmlns":
			content = a.Value
		}
	}
	id := make([]byte, 8)
	rand.Read(id)
	if _, err := io.WriteString(c.w, "<?xml version='1.0'?><stream:stream from='"+escaped(from)+"' id='"+hex.EncodeToString(id)+
		"' version='1.0' xmlns='"+escaped(content)+"' xmlns:stream='"+xmppStreams+"'><stream:features><starttls xmlns='"+xmppTLS+
		"'><required/></starttls></stream:features>"); err != nil {
		return err
	}

	asked, err := xmppElement(d)
	if err != nil {
		return err
	}
	if asked.Name.Space != xmppTLS || asked.Name.Local != "starttls" {
		io.WriteString(c.w, "<stream:error><policy-violation xmlns='urn:ietf:params:xml:ns:xmpp-streams'/></stream:error></stream:stream>")
		return fmt.Errorf("%w: it sent <%s> before <starttls/>", errNotUpgraded, asked.Name.Local)
	}
	if err := d.Skip(); err != nil {
		return fmt.Errorf("%w: %w", errNotUpgraded, err)
	}
	_, err = io.WriteString(c.w, "<proceed xmlns='"+xmppTLS+"'/>")
	return err
}

func (xmpp) greeted(*bufio.Reader) error { return nil }

// xmppElement is the next element d starts, past the declaration and whitespace. A
// DTD is refused, as RFC 6120 has it.
func xmppElement(d *xml.Decoder) (xml.StartElement, error) {
	for range openingTurns {
		t, err := d.Token()
		if err != nil {
			return xml.StartElement{}, fmt.Errorf("%w: %w", errNotUpgraded, err)
		}
		switch t := t.(type) {
		case xml.StartElement:
			return t, nil
		case xml.Directive:
			return xml.StartElement{}, fmt.Errorf("%w: it sent a DTD", errNotUpgraded)
		}
	}
	return xml.StartElement{}, errNotUpgraded
}

func escaped(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}
