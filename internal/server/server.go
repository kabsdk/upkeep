// Package server is the Upkeep server as far as it is built: it knows its list of agents, and passes lease messages from
// one to another. It can neither make nor read one: each is sealed by its sender, and checked by its receiver (decision
// 38). So a hijacked server can delay, drop or repeat them, which the protocol allows for (decision 31), and no more.
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/version"
)

// Limits on what an agent sends.
const (
	maxMessage  = 256 << 10        // the longest message that the server reads
	helloWithin = 30 * time.Second // after the connection
	queue       = 64               // messages that wait for one agent; more are dropped
	perSecond   = 20               // lease messages that an agent may send each second, after a burst of
	burst       = 100
)

// Server passes lease messages on between the agents in its list.
type Server struct {
	upkeepv1.UnimplementedUpkeepServer
	cfg    *Config
	log    *slog.Logger
	now    func() time.Time
	agents map[string]bool
	cert   tls.Certificate
	// Every so often the server reads the CA and the CRL again if they changed, and looks at each stream's certificate.
	every time.Duration
	hello time.Duration // how long it waits for an agent's Hello

	mu       sync.Mutex
	ca       *identity.CA
	stamps   [2]stamp // of the CA and the CRL, when they were read
	sessions map[string]*session
}

// stamp tells whether a file has changed.
type stamp struct {
	mod  time.Time
	size int64
}

// session is one agent's stream.
type session struct {
	name string
	cert *x509.Certificate
	out  chan *upkeepv1.ServerMsg
	ctx  context.Context
	end  context.CancelCauseFunc

	// Only the stream's own loop uses these.
	tokens  float64
	filled  time.Time
	dropped int
	told    time.Time
}

// New reads the server's certificate and key, the CA and the CRL. Without any of them it can't serve.
func New(cfg *Config, log *slog.Logger, now func() time.Time) (*Server, error) {
	s := &Server{cfg: cfg, log: log, now: now, agents: map[string]bool{}, every: 30 * time.Second, hello: helloWithin, sessions: map[string]*session{}}
	for _, a := range cfg.Agents {
		s.agents[a] = true
	}
	var err error
	if s.ca, s.stamps, err = s.readCA(); err != nil {
		return nil, err
	}
	certPEM, err := readFile(cfg.TLS.Cert)
	if err != nil {
		return nil, err
	}
	cert, err := identity.ReadCertificate(certPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.TLS.Cert, err)
	}
	if fi, err := os.Stat(cfg.TLS.Key); err != nil {
		return nil, err
	} else if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s can be read by others than its owner (mode %04o); only the server may read it", cfg.TLS.Key, fi.Mode().Perm())
	}
	keyPEM, err := readFile(cfg.TLS.Key)
	if err != nil {
		return nil, err
	}
	key, err := identity.Key(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.TLS.Key, err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("%s is for another key than the one in %s", cfg.TLS.Cert, cfg.TLS.Key)
	}
	if err := s.ca.Check(cert, cfg.Name, identity.Server, now()); err != nil {
		return nil, fmt.Errorf("%s isn't the server's certificate for %s: %w", cfg.TLS.Cert, cfg.Name, err)
	}
	s.cert = tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key, Leaf: cert}
	return s, nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, identity.MaxFile+1))
	if err == nil && len(b) > identity.MaxFile {
		err = fmt.Errorf("%s is longer than %d KiB", path, identity.MaxFile>>10)
	}
	return b, err
}

// readCA reads the CA's certificates and the CRL. A CRL that the CA didn't sign, or none, and the server takes nobody.
func (s *Server) readCA() (*identity.CA, [2]stamp, error) {
	var stamps [2]stamp
	var data [2][]byte
	for i, path := range []string{s.cfg.TLS.CA, s.cfg.TLS.CRL} {
		fi, err := os.Stat(path)
		if err != nil {
			return nil, stamps, err
		}
		stamps[i] = stamp{fi.ModTime(), fi.Size()}
		if data[i], err = readFile(path); err != nil {
			return nil, stamps, err
		}
	}
	ca, err := identity.ReadCA(data[0])
	if err != nil {
		return nil, stamps, fmt.Errorf("%s: %w", s.cfg.TLS.CA, err)
	}
	if err := ca.ReadCRL(data[1]); err != nil {
		return nil, stamps, fmt.Errorf("%s: %w", s.cfg.TLS.CRL, err)
	}
	return ca, stamps, nil
}

func (s *Server) currentCA() *identity.CA {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ca
}

// admit says why the certificate of a connection isn't an agent's, or nil if it is. Whether the agent is in the list is
// looked at on the stream, where the agent can be told.
func (s *Server) admit(chain []*x509.Certificate) error {
	c := chain[0]
	if len(c.DNSNames) != 1 {
		return fmt.Errorf("a certificate for %q, and not for one name", c.DNSNames)
	}
	ca := s.currentCA()
	if err := ca.Check(c, c.DNSNames[0], identity.Connection, s.now()); err != nil {
		return fmt.Errorf("the certificate for %q: %w", c.DNSNames[0], err)
	}
	if err := ca.SaysWhatItRevoked(c); err != nil {
		return fmt.Errorf("the certificate for %q: %w", c.DNSNames[0], err)
	}
	return nil
}

// Serve takes agents on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{s.cert},
		ClientAuth:   tls.RequireAnyClientCert, // checked by admit, against Upkeep's CA alone
		VerifyConnection: func(cs tls.ConnectionState) error {
			if err := s.admit(cs.PeerCertificates); err != nil {
				s.log.Warn("refused a connection", "error", err)
				return err
			}
			return nil
		},
	}
	g := grpc.NewServer(grpc.Creds(credentials.NewTLS(cfg)), grpc.MaxRecvMsgSize(maxMessage), grpc.MaxConcurrentStreams(2),
		grpc.ConnectionTimeout(10*time.Second),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: time.Minute, Timeout: 20 * time.Second}))
	upkeepv1.RegisterUpkeepServer(g, s)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go s.watch(ctx)
	go func() {
		<-ctx.Done()
		g.Stop()
	}()
	err := g.Serve(l)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// Session is one agent's stream: a Hello, then lease messages both ways until either side ends it.
func (s *Server) Session(stream upkeepv1.Upkeep_SessionServer) error {
	ctx := stream.Context()
	cert, err := peerCert(ctx)
	if err != nil {
		return status.Error(codes.Unauthenticated, err.Error())
	}
	name := cert.DNSNames[0]
	if !s.agents[name] {
		s.log.Warn("refused an agent that isn't in the list of agents", "agent", name)
		return status.Errorf(codes.PermissionDenied, "%s isn't in the Upkeep server's list of agents", name)
	}
	in, failed := make(chan *upkeepv1.AgentMsg), make(chan error, 1)
	go func() {
		for {
			m, err := stream.Recv()
			if err != nil {
				failed <- err
				return
			}
			select {
			case in <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	var hello *upkeepv1.Hello
	select {
	case m := <-in:
		hello = m.GetHello()
	case err := <-failed:
		return err
	case <-time.After(s.hello):
		return status.Errorf(codes.DeadlineExceeded, "no Hello within %s", s.hello)
	}
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first message isn't a Hello")
	}
	if hello.GetName() != name {
		return status.Errorf(codes.PermissionDenied, "the Hello is from %q, and the certificate for %s", short(hello.GetName()), name)
	}
	sess := s.open(ctx, name, cert)
	defer s.close(sess)
	if err := stream.Send(&upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Welcome{Welcome: &upkeepv1.Welcome{Version: version.Version}}}); err != nil {
		return err
	}
	s.log.Info("an agent connected", "agent", name, "boot", short(hello.GetBootId()), "version", short(hello.GetVersion()))
	for {
		select {
		case m := <-in:
			l := m.GetLease()
			if l == nil {
				return status.Error(codes.InvalidArgument, "a message that isn't a lease message")
			}
			s.relay(sess, l)
		case m := <-sess.out:
			if err := stream.Send(m); err != nil {
				return err
			}
		case err := <-failed:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-sess.ctx.Done():
			return status.Error(codes.Unavailable, context.Cause(sess.ctx).Error())
		}
	}
}

func peerCert(ctx context.Context) (*x509.Certificate, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, errors.New("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 || len(info.State.PeerCertificates[0].DNSNames) != 1 {
		return nil, errors.New("no certificate")
	}
	return info.State.PeerCertificates[0], nil
}

// short is what the server logs of text that an agent says about itself.
func short(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
	if r := []rune(s); len(r) > 64 {
		return string(r[:64]) + "..."
	}
	return s
}

// open takes an agent's stream. An older one under the same name ends: it may be what a cut network left behind.
func (s *Server) open(ctx context.Context, name string, cert *x509.Certificate) *session {
	ctx, end := context.WithCancelCause(ctx)
	sess := &session{name: name, cert: cert, out: make(chan *upkeepv1.ServerMsg, queue), ctx: ctx, end: end}
	s.mu.Lock()
	old := s.sessions[name]
	s.sessions[name] = sess
	s.mu.Unlock()
	if old != nil {
		old.end(errors.New("a newer stream of the same agent took its place"))
		s.log.Warn("a newer stream of an agent took the place of the older one", "agent", name)
	}
	return sess
}

func (s *Server) close(sess *session) {
	s.mu.Lock()
	if s.sessions[sess.name] == sess {
		delete(s.sessions, sess.name)
	}
	s.mu.Unlock()
	sess.end(nil)
	if sess.dropped > 0 {
		s.log.Warn("dropped lease messages", "from", sess.name, "count", sess.dropped)
	}
	s.log.Info("an agent's stream ended", "agent", sess.name, "why", context.Cause(sess.ctx))
}

// relay passes a lease message on to the agent it is for, if that one is connected. Otherwise it is dropped: the protocol
// asks again (decision 31), and a message that was kept would only be older.
func (s *Server) relay(from *session, m *upkeepv1.LeaseMsg) {
	now := s.now()
	why := ""
	switch {
	case !from.take(now):
		why = fmt.Sprintf("it sends more than %d a second", perSecond)
	case sealed.Message{Body: m.Body, Cert: m.Cert, Sig: m.Sig}.TooLong():
		why = "it is too long"
	case m.To == from.name:
		why = "it is for its sender"
	case !s.agents[m.To]:
		why = fmt.Sprintf("it is for %q, which isn't in the list of agents", short(m.To))
	default:
		s.mu.Lock()
		to := s.sessions[m.To]
		s.mu.Unlock()
		if to == nil {
			return
		}
		select {
		case to.out <- &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Lease{Lease: m}}:
			return
		default:
			why = fmt.Sprintf("%s doesn't take its messages fast enough", m.To)
		}
	}
	from.dropped++
	if now.Sub(from.told) >= time.Minute {
		s.log.Warn("dropped lease messages", "from", from.name, "count", from.dropped, "last", why)
		from.dropped, from.told = 0, now
	}
}

// take takes one of the agent's tokens, if it has one.
func (sess *session) take(now time.Time) bool {
	if sess.filled.IsZero() {
		sess.tokens = burst
	} else {
		sess.tokens = min(burst, sess.tokens+now.Sub(sess.filled).Seconds()*perSecond)
	}
	sess.filled = now
	if sess.tokens < 1 {
		return false
	}
	sess.tokens--
	return true
}

// watch reads the CA and the CRL again when they change, and ends the stream of an agent whose certificate isn't good
// any more: revoked, or expired.
func (s *Server) watch(ctx context.Context) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.look()
		}
	}
}

func (s *Server) look() {
	s.mu.Lock()
	old := s.stamps
	s.mu.Unlock()
	var now [2]stamp
	for i, path := range []string{s.cfg.TLS.CA, s.cfg.TLS.CRL} {
		if fi, err := os.Stat(path); err == nil {
			now[i] = stamp{fi.ModTime(), fi.Size()}
		}
	}
	if now != old {
		ca, stamps, err := s.readCA()
		s.mu.Lock()
		if err != nil {
			s.stamps = now // said once, until it changes again
			s.mu.Unlock()
			s.log.Error("the CA or the CRL changed, and can't be used; the server goes on with the ones it had", "error", err)
		} else {
			s.ca, s.stamps = ca, stamps
			s.mu.Unlock()
			s.log.Info("read the CA and the CRL again", "revoked", ca.Revoked())
		}
	}
	s.mu.Lock()
	ca, all := s.ca, make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	s.mu.Unlock()
	for _, sess := range all {
		err := ca.Check(sess.cert, sess.name, identity.Connection, s.now())
		if err == nil {
			err = ca.SaysWhatItRevoked(sess.cert)
		}
		if err != nil {
			sess.end(fmt.Errorf("its certificate isn't good any more: %w", err))
			s.log.Warn("ended the stream of an agent whose certificate isn't good any more", "agent", sess.name, "error", err)
		}
	}
}
