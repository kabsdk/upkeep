package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"google.golang.org/grpc/credentials"

	"github.com/kabsdk/upkeep/internal/keys"
)

// agentConn is an agent's connection from the end of its handshake on: before that, nobody knows whether the other end has the key that it
// shows. An agent has one. When a newer one takes its place, when the agent is quarantined and when its line goes, all of it ends, and not
// only the stream: whoever was put out cannot come back on it.
type agentConn struct {
	net.Conn
	credentials.CommonAuthInfo
	s    *Server
	name string
	key  keys.Hash
	from string
	ctx  context.Context // until the connection ends; its cause says why
	stop context.CancelCauseFunc
}

// lastWord is how long the agent has to hear why its connection ends.
const lastWord = time.Second

// errNewer is why a connection ends whose place another has.
var errNewer = errors.New("a newer connection took its place")

// errOlder is why a handshake counts for nothing that ends after one that began later. Whoever was in upkeep-connect may have it from then.
var errOlder = errors.New("its handshake began before that of a connection which the agent has had since")

// errPutOut marks the end of a connection whose agent and key are not in the list any more. It says nothing itself.
var errPutOut = errors.New("")

func (c *agentConn) AuthType() string { return "upkeep" }

// end ends the connection. Nothing that comes on it counts any more.
func (c *agentConn) end(why error) {
	c.stop(why)
	c.s.mu.Lock()
	sess := c.s.sessions[c.name]
	c.s.mu.Unlock()
	if sess != nil && sess.conn == c { // open takes none after stop
		sess.end(why)
	}
	time.AfterFunc(lastWord, func() { c.Close() })
}

func (c *agentConn) Close() error {
	c.s.mu.Lock()
	if c.s.conns[c.name] == c {
		delete(c.s.conns, c.name)
	}
	c.s.mu.Unlock()
	c.stop(errors.New("the connection ended"))
	return c.Conn.Close()
}

// begin makes a connection whose handshake is finished the one of that agent, if the list still has it so.
func (s *Server) begin(conn net.Conn, accepted time.Time, name string, key keys.Hash) (*agentConn, error) {
	c := &agentConn{Conn: conn, s: s, name: name, key: key, from: conn.RemoteAddr().String()}
	c.ctx, c.stop = context.WithCancelCause(context.Background())
	s.mu.Lock()
	if why := s.refuses(name, key); why != "" { // it changed during the handshake
		s.mu.Unlock()
		c.stop(nil)
		s.turnAway(name, c.from, why)
		return nil, fmt.Errorf("%s: %s", name, why)
	}
	n := s.nameOf(name)
	if accepted.Before(n.accepted) {
		s.mu.Unlock()
		c.stop(nil)
		s.refuse(c.from, fmt.Errorf("%s: %w", name, errOlder))
		return nil, errOlder
	}
	n.accepted = accepted
	old := s.conns[name]
	s.conns[name] = c
	var left []turned
	if s.outOf(name, key) == nil { // else its stream is refused
		delete(s.turnedAway, name)
		delete(s.turnedAway, noName(addressOnly(c.from)))
		left = s.turnedOver(n, c.from, s.now())
	}
	s.mu.Unlock()
	s.logTurned(left...)
	if old != nil {
		old.end(fmt.Errorf("%w: %s's, from %s", errNewer, name, c.from))
		if s.agentSays(name, aboutStream) {
			s.log.Warn(fmt.Sprintf("a newer connection of %s, from %s, took the place of the one from %s", name, c.from, old.from), "agent", name)
		}
	}
	return c, nil
}

// admit says why whoever shows this is not let in, or gives the name: then the handshake goes on, which shows whether the key is theirs.
func (s *Server) admit(cs tls.ConnectionState, from string) (name string, err error) {
	name, key, err := keys.Shown(cs)
	if err != nil {
		s.refuse(from, err)
		return "", err
	}
	s.mu.Lock()
	why := s.refuses(name, key)
	s.mu.Unlock()
	if why != "" {
		s.turnAway(name, from, why)
		return "", fmt.Errorf("%s: %s", name, why)
	}
	return name, nil
}

// agentsTLS is how the agents' port does the handshake.
func (s *Server) agentsTLS() *tls.Config {
	base := &tls.Config{
		MinVersion:             tls.VersionTLS13,
		CurvePreferences:       keys.Exchanges,
		Certificates:           []tls.Certificate{s.cert},
		ClientAuth:             tls.RequestClientCert, // admit looks at it, also when there is none
		SessionTicketsDisabled: true,                  // each connection shows the key again
	}
	cfg := base.Clone()
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		from := hello.Conn.RemoteAddr().String()
		if err := hello.SupportsCertificate(&s.cert); err != nil {
			s.refuse(from, fmt.Errorf("it cannot check a key such as the Upkeep server's, as no agent of version 0.1 can: %w", err))
		}
		c := base.Clone()
		c.VerifyConnection = func(cs tls.ConnectionState) error {
			name, err := s.admit(cs, from)
			if h, ok := hello.Conn.(*handshake); ok {
				h.name = name
			}
			return err
		}
		return c, nil
	}
	return cfg
}

// handshake is a connection during its handshake.
type handshake struct {
	net.Conn
	name string // that it showed with this agent's key, from admit on
}

// byKey finishes the handshakes of the agents' port.
type byKey struct {
	credentials.TransportCredentials
	s *Server
}

func (b byKey) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	h, accepted := &handshake{Conn: raw}, time.Now()
	conn, info, err := b.TransportCredentials.ServerHandshake(h)
	if err != nil {
		if h.name != "" && !errors.Is(err, net.ErrClosed) { // which the places log
			b.s.refuse(raw.RemoteAddr().String(), fmt.Errorf("it shows the name and the key of %s, and the handshake failed before it proved that it has that key: %w", h.name, err))
		} else if op := (*net.OpError)(nil); h.name == "" && errors.As(err, &op) && op.Op == "remote error" && strings.Contains(op.Err.Error(), "certificate") {
			// Its alert, right after it saw the server's key. An agent shows its own only after that, so nobody knows which one it is.
			b.s.turnAway("", raw.RemoteAddr().String(), "it does not take this Upkeep server's key. If it is an agent, its list of machines needs the line that sudo upkeep-server key prints")
		}
		return nil, nil, err
	}
	var c *agentConn
	name, key, err := keys.Shown(info.(credentials.TLSInfo).State)
	if err == nil {
		c, err = b.s.begin(conn, accepted, name, key)
	}
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	if p, ok := raw.(*placed); ok { // it has shown who it is, and keeps its place
		p.shown(name)
	}
	return c, c, nil
}

func (b byKey) Clone() credentials.TransportCredentials {
	return byKey{b.TransportCredentials.Clone(), b.s}
}

// placesFor is how many connections the agents' port has at once: with fewer, the agents could not all connect together after the server's
// start when they come from one address, as half of the places are for those in their handshake, and half of these for one address.
func placesFor(r *roster) int { return max(64, 4*len(r.names)) }

// addressOnly is an address without its port, or nothing if it is not one.
func addressOnly(from string) string {
	ap, err := netip.ParseAddrPort(from)
	if err != nil {
		return ""
	}
	return ap.Addr().Unmap().String()
}
