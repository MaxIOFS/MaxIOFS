// Package ldaptest is an LDAP directory for tests: it speaks the protocol a
// client speaks (bind, search, StartTLS, unbind), over plain LDAP, LDAPS or
// StartTLS, and answers from the entries it is given.
package ldaptest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ber "github.com/go-asn1-ber/asn1-ber"
)

// Modes of a directory, as the client names them.
const (
	ModeNone     = "none"
	ModeTLS      = "tls"
	ModeSTARTTLS = "starttls"
)

// Entry is an entry of the directory: its DN, its attributes, and the
// password a bind as it takes, none when it takes no bind.
type Entry struct {
	DN       string
	Attrs    map[string][]string
	Password string
}

// Options say what a directory holds and how it is reached.
type Options struct {
	Mode    string // ModeNone (default), ModeTLS or ModeSTARTTLS
	Entries []Entry
}

// Server is a running test directory.
type Server struct {
	Host string
	Port int

	opts     Options
	tls      *tls.Config
	listener net.Listener
	mu       sync.Mutex
	conns    map[net.Conn]bool
	binds    atomic.Int64
	searches atomic.Int64
}

// LDAP result codes the directory answers with.
const (
	resultSuccess             = 0
	resultSizeLimitExceeded   = 4
	resultProtocolError       = 2
	resultInvalidCredentials  = 49
	resultUnwillingToPerform  = 53
	startTLSOID               = "1.3.6.1.4.1.1466.20037"
	applicationBindRequest    = 0
	applicationBindResponse   = 1
	applicationUnbindRequest  = 2
	applicationSearchRequest  = 3
	applicationSearchEntry    = 4
	applicationSearchDone     = 5
	applicationAbandonRequest = 16
	applicationExtendedReq    = 23
	applicationExtendedResp   = 24
)

// Start runs a directory on 127.0.0.1 until the test ends.
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	s := &Server{opts: opts, tls: selfSigned(t), conns: map[net.Conn]bool{}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ldaptest: listen: %v", err)
	}
	if opts.Mode == ModeTLS {
		listener = tls.NewListener(listener, s.tls)
	}
	s.listener = listener
	s.Host, s.Port = "127.0.0.1", listener.Addr().(*net.TCPAddr).Port
	go s.serve()
	t.Cleanup(s.Stop)
	return s
}

// Stop takes the directory down: it closes its listener and every connection.
func (s *Server) Stop() {
	_ = s.listener.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for conn := range s.conns {
		_ = conn.Close()
	}
}

// Binds and Searches are how many of each the directory answered.
func (s *Server) Binds() int64    { return s.binds.Load() }
func (s *Server) Searches() int64 { return s.searches.Load() }

func (s *Server) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = true
		s.mu.Unlock()
		go s.session(conn)
	}
}

func (s *Server) session(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()
	var r io.Reader = conn
	var w io.Writer = conn
	for {
		packet, err := ber.ReadPacket(r)
		if err != nil || len(packet.Children) < 2 {
			return
		}
		id, _ := packet.Children[0].Value.(int64)
		op := packet.Children[1]
		switch op.Tag {
		case applicationBindRequest:
			s.binds.Add(1)
			write(w, result(id, applicationBindResponse, s.bind(op), ""))
		case applicationSearchRequest:
			s.searches.Add(1)
			s.search(w, id, op)
		case applicationExtendedReq:
			if s.opts.Mode != ModeSTARTTLS || len(op.Children) == 0 || op.Children[0].Data.String() != startTLSOID {
				write(w, result(id, applicationExtendedResp, resultProtocolError, "unsupported extended operation"))
				continue
			}
			write(w, result(id, applicationExtendedResp, resultSuccess, ""))
			secured := tls.Server(conn, s.tls)
			if secured.Handshake() != nil {
				return
			}
			r, w = secured, secured
		case applicationUnbindRequest:
			return
		case applicationAbandonRequest:
		default:
			write(w, result(id, applicationExtendedResp, resultUnwillingToPerform, "unsupported operation"))
		}
	}
}

// bind answers a simple bind: an anonymous one, or one with the password of
// its entry.
func (s *Server) bind(op *ber.Packet) int {
	if len(op.Children) < 3 {
		return resultProtocolError
	}
	dn, _ := op.Children[1].Value.(string)
	password := op.Children[2].Data.String()
	if dn == "" && password == "" {
		return resultSuccess
	}
	for _, e := range s.opts.Entries {
		if strings.EqualFold(e.DN, dn) && e.Password != "" && e.Password == password {
			return resultSuccess
		}
	}
	return resultInvalidCredentials
}

// search answers the entries under base, in its scope, that pass its filter,
// at most sizeLimit of them.
func (s *Server) search(w io.Writer, id int64, op *ber.Packet) {
	if len(op.Children) < 8 {
		write(w, result(id, applicationSearchDone, resultProtocolError, "malformed search"))
		return
	}
	base, _ := op.Children[0].Value.(string)
	scope, _ := op.Children[1].Value.(int64)
	sizeLimit, _ := op.Children[3].Value.(int64)
	filter := op.Children[6]
	var wanted []string
	for _, a := range op.Children[7].Children {
		if name, ok := a.Value.(string); ok {
			wanted = append(wanted, name)
		}
	}
	sent := 0
	for _, e := range s.opts.Entries {
		if !inScope(e.DN, base, scope) || !matches(filter, e) {
			continue
		}
		if sizeLimit > 0 && int64(sent) == sizeLimit {
			write(w, result(id, applicationSearchDone, resultSizeLimitExceeded, ""))
			return
		}
		write(w, entryPacket(id, e, wanted))
		sent++
	}
	write(w, result(id, applicationSearchDone, resultSuccess, ""))
}

func inScope(dn, base string, scope int64) bool {
	dn, base = strings.ToLower(dn), strings.ToLower(base)
	switch scope {
	case 0:
		return dn == base
	case 1:
		rdn, parent, ok := strings.Cut(dn, ",")
		return ok && rdn != "" && parent == base
	default:
		return base == "" || dn == base || strings.HasSuffix(dn, ","+base)
	}
}

// matches evaluates a search filter on an entry: and, or, not, equality,
// substrings, presence and ordering, values compared without case.
func matches(f *ber.Packet, e Entry) bool {
	switch f.Tag {
	case 0:
		for _, c := range f.Children {
			if !matches(c, e) {
				return false
			}
		}
		return true
	case 1:
		for _, c := range f.Children {
			if matches(c, e) {
				return true
			}
		}
		return false
	case 2:
		return len(f.Children) == 1 && !matches(f.Children[0], e)
	case 3, 5, 6, 8:
		if len(f.Children) != 2 {
			return false
		}
		attr, want := text(f.Children[0]), strings.ToLower(text(f.Children[1]))
		for _, v := range values(e, attr) {
			v = strings.ToLower(v)
			switch {
			case f.Tag == 5 && v >= want, f.Tag == 6 && v <= want, (f.Tag == 3 || f.Tag == 8) && v == want:
				return true
			}
		}
		return false
	case 4:
		if len(f.Children) != 2 {
			return false
		}
		attr := text(f.Children[0])
		for _, v := range values(e, attr) {
			if substringsMatch(strings.ToLower(v), f.Children[1].Children) {
				return true
			}
		}
		return false
	case 7:
		return len(values(e, f.Data.String())) > 0 || strings.EqualFold(f.Data.String(), "objectClass")
	}
	return false
}

func substringsMatch(v string, parts []*ber.Packet) bool {
	for _, p := range parts {
		piece := strings.ToLower(p.Data.String())
		switch p.Tag {
		case 0:
			if !strings.HasPrefix(v, piece) {
				return false
			}
			v = v[len(piece):]
		case 1:
			i := strings.Index(v, piece)
			if i < 0 {
				return false
			}
			v = v[i+len(piece):]
		case 2:
			if !strings.HasSuffix(v, piece) {
				return false
			}
		}
	}
	return true
}

func text(p *ber.Packet) string {
	if v, ok := p.Value.(string); ok {
		return v
	}
	return p.Data.String()
}

func values(e Entry, attr string) []string {
	for name, v := range e.Attrs {
		if strings.EqualFold(name, attr) {
			return v
		}
	}
	return nil
}

func entryPacket(id int64, e Entry, wanted []string) *ber.Packet {
	p := envelope(id)
	op := ber.Encode(ber.ClassApplication, ber.TypeConstructed, applicationSearchEntry, nil, "SearchResultEntry")
	op.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, e.DN, "objectName"))
	attrs := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "attributes")
	for name, vals := range e.Attrs {
		if !wantedAttr(name, wanted) {
			continue
		}
		attr := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "attribute")
		attr.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, name, "type"))
		set := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSet, nil, "vals")
		for _, v := range vals {
			set.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, v, "value"))
		}
		attr.AppendChild(set)
		attrs.AppendChild(attr)
	}
	op.AppendChild(attrs)
	p.AppendChild(op)
	return p
}

func wantedAttr(name string, wanted []string) bool {
	if len(wanted) == 0 {
		return true
	}
	for _, w := range wanted {
		if w == "*" || strings.EqualFold(w, name) {
			return true
		}
	}
	return false
}

func envelope(id int64) *ber.Packet {
	p := ber.Encode(ber.ClassUniversal, ber.TypeConstructed, ber.TagSequence, nil, "LDAP Response")
	p.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagInteger, id, "MessageID"))
	return p
}

func result(id int64, tag ber.Tag, code int, message string) *ber.Packet {
	p := envelope(id)
	op := ber.Encode(ber.ClassApplication, ber.TypeConstructed, tag, nil, "Response")
	op.AppendChild(ber.NewInteger(ber.ClassUniversal, ber.TypePrimitive, ber.TagEnumerated, int64(code), "resultCode"))
	op.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, "", "matchedDN"))
	op.AppendChild(ber.NewString(ber.ClassUniversal, ber.TypePrimitive, ber.TagOctetString, message, "diagnosticMessage"))
	p.AppendChild(op)
	return p
}

func write(w io.Writer, p *ber.Packet) {
	_, _ = w.Write(p.Bytes())
}

func selfSigned(t testing.TB) *tls.Config {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ldaptest: key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "ldaptest"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("ldaptest: certificate: %v", err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}
}
