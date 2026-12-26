// Package connect is upkeep-connect: the one part of an agent that speaks to the network (decision 32). It runs as a
// user of its own, and reads no file of Upkeep's: the agent gives it its settings on the local socket. It keeps a
// stream to the Upkeep server, passes lease messages both ways, and tells the agent whether it is connected, and if
// not, why.
//
// It checks the server's key, which the agent cannot, as it never sees the connection. This machine's key it does not have: the
// agent signs its part of each handshake. It does not check the lease messages: they are sealed, and the agent checks each
// one it gets (decision 38).
package connect

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/version"
)

const (
	maxMessage    = 256 << 10        // the longest message that is read from the server, as the server reads the agents'
	welcomeWithin = 30 * time.Second // after the Hello
	queue         = 64               // lease messages from the agent that wait for the stream; more are dropped
	writeWithin   = 10 * time.Second // for the agent to read what upkeep-connect tells it
	// A stream that lasted this long was a good one: after it, upkeep-connect tries again at once.
	lasted   = time.Minute
	oddLines = 10 // lines a minute about messages of the server's that the agent does not take; the rest are counted
)

var signWithin = 10 * time.Second // for the agent to sign a handshake

// Problem says what is wrong with settings, or "" if nothing is. It names the key of the agent's config that each comes
// from: the agent's check-config refuses all of these, so one here is a bug, or an agent of another version.
func Problem(s *link.Settings) string {
	d := func(x time.Duration) string { return agentconfig.Duration{Duration: x}.String() }
	outside := func(key string, x, least time.Duration) string {
		return fmt.Sprintf("%s, %s, is not from %s to %s", key, d(x), d(least), d(agentconfig.MaxWait))
	}
	switch {
	case agentconfig.NameProblem(s.Name) != "":
		return "agent_name: " + agentconfig.NameProblem(s.Name)
	case agentconfig.NameProblem(s.Server) != "":
		return "upkeep_server.name: " + agentconfig.NameProblem(s.Server)
	case s.BootID == "":
		return "no boot ID"
	case len(s.Certificate) == 0:
		return "this machine has no key that can be used"
	case len(s.ServerKeys) == 0:
		return "no key of the Upkeep server"
	case s.Keepalive < agentconfig.MinKeepalive || s.Keepalive > agentconfig.MaxWait:
		return outside("connection.keepalive", s.Keepalive, agentconfig.MinKeepalive)
	case s.ReconnectMin < agentconfig.MinReconnect || s.ReconnectMin > agentconfig.MaxWait:
		return outside("connection.reconnect_min", s.ReconnectMin, agentconfig.MinReconnect)
	case s.ReconnectMax < agentconfig.MinReconnect || s.ReconnectMax > agentconfig.MaxWait:
		return outside("connection.reconnect_max", s.ReconnectMax, agentconfig.MinReconnect)
	case s.ReconnectMax < s.ReconnectMin:
		return fmt.Sprintf("connection.reconnect_min, %s, is longer than connection.reconnect_max, %s", d(s.ReconnectMin), d(s.ReconnectMax))
	}
	host, port, err := net.SplitHostPort(s.Address)
	if n, perr := strconv.Atoi(port); err != nil || host == "" || perr != nil || n < 1 || n > 65535 {
		return fmt.Sprintf("upkeep_server.address, %q, is not host:port", s.Address)
	}
	return ""
}

// client is upkeep-connect's end of the agent's socket.
type client struct {
	agent net.Conn
	log   *slog.Logger
	end   context.CancelCauseFunc

	wmu  sync.Mutex
	told *link.State // what the agent was told last

	toServer chan *upkeepv1.AgentMsg // the runs' messages
	answers  chan *upkeepv1.AgentMsg // the agent's answers, apart, so that a run's messages never crowd them out
	lastSeq  atomic.Uint64           // the last job request the agent answered, for the Hello
	signed   chan *link.Signed

	smu      sync.Mutex
	status   *upkeepv1.AgentStatus // the agent's last report, for after each Welcome (decision 47)
	statuses chan struct{}         // a new one came

	odd journal.Few // what the server sent and the agent does not take. The stream's, of which there is one at a time
}

// dropped says that a message of the server's was dropped: of the first few each minute, and of the others how many there were.
func (c *client) dropped(why string, args ...any) {
	if !c.odd.Take(time.Now(), oddLines) {
		return
	}
	if n := c.odd.Unsaid(); n > 0 {
		why += fmt.Sprintf(", as %d more were before it", n)
	}
	c.log.Warn(why, args...)
}

// Run serves the agent on its socket until the agent ends the connection, or ctx ends. It says why it ended.
func Run(ctx context.Context, agent net.Conn, log *slog.Logger) error {
	return (&client{agent: agent, log: log}).run(ctx)
}

func (c *client) run(ctx context.Context) error {
	ctx, c.end = context.WithCancelCause(ctx)
	defer c.end(nil)
	go func() {
		<-ctx.Done()
		c.agent.Close() // which ends a read
	}()
	r := link.NewReader(c.agent, link.ToConnect, link.KindSettings|link.KindLease|link.KindAnswer|link.KindRuns|link.KindStatus|link.KindSigned)
	m, err := r.Read()
	if errors.Is(err, io.EOF) {
		return errors.New("the agent ended the connection before it sent the settings. It takes only user " + link.User +
			", and its journal says why")
	}
	if err != nil {
		return fmt.Errorf("the agent: %w", err)
	}
	if m.Settings == nil {
		return errors.New("the agent's first message is not the settings")
	}
	settings, leases := make(chan *link.Settings, 1), make(chan *link.Lease, queue)
	c.toServer, c.answers = make(chan *upkeepv1.AgentMsg, queue), make(chan *upkeepv1.AgentMsg, queue)
	c.statuses, c.signed = make(chan struct{}, 1), make(chan *link.Signed, 1)
	c.lastSeq.Store(m.Settings.LastSeq)
	go c.read(r, settings, leases)

	cur, attempt := m.Settings, 0
	for {
		since := time.Now()
		up, next, err := c.session(ctx, cur, settings, leases)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if next != nil { // connect again at once with the new ones
			cur, attempt = next, 0
			continue
		}
		if up && time.Since(since) >= lasted {
			attempt = 0
		}
		c.tell(link.State{Why: err.Error(), Refused: errors.As(err, new(refused))})
		// With settings that cannot be used, only new ones help.
		t := time.NewTimer(time.Duration(1<<63 - 1))
		if Problem(cur) == "" {
			t.Reset(wait(cur, attempt, rand.N[time.Duration]))
		}
		attempt++
	waiting:
		for {
			select {
			case <-t.C:
				break waiting
			case s := <-settings:
				if !same(s, cur) {
					t.Stop()
					cur, attempt = s, 0
					break waiting
				}
			case <-leases: // nobody would get it, and the protocol asks again (decision 31)
			case <-c.toServer: // the agent sends it again
			case <-c.answers: // the next Hello says the number
			case <-c.statuses: // sent after the next Welcome
			case <-ctx.Done():
				t.Stop()
				return context.Cause(ctx)
			}
		}
	}
}

// read reads what the agent sends, until it ends the connection.
func (c *client) read(r *link.Reader, settings chan *link.Settings, leases chan *link.Lease) {
	for {
		m, err := r.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("the agent ended the connection, and its journal says why")
			} else {
				err = fmt.Errorf("the agent: %w", err)
			}
			c.end(err)
			return
		}
		switch {
		case m.Settings != nil:
			select {
			case <-settings: // the newer settings count
			default:
			}
			settings <- m.Settings
		case m.Lease != nil:
			select {
			case leases <- m.Lease:
			default: // the stream does not take them as fast as the agent sends them
			}
		case m.Status != nil:
			c.smu.Lock()
			c.status = statusOf(m.Status)
			c.smu.Unlock()
			select {
			case c.statuses <- struct{}{}:
			default:
			}
		case m.Signed != nil:
			select {
			case <-c.signed: // for a handshake that is over
			default:
			}
			c.signed <- m.Signed
		case m.Answer != nil:
			c.lastSeq.Store(m.Answer.Last)
			select {
			case c.answers <- toServer(m):
			default: // the next Hello says the number
			}
		default: // a run's messages
			select {
			case c.toServer <- toServer(m):
			default: // the agent sends them again
			}
		}
	}
}

// write tells the agent something. If it cannot, the connection to the agent is over.
func (c *client) write(m link.Msg) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	err := c.agent.SetWriteDeadline(time.Now().Add(writeWithin))
	if err == nil {
		err = link.Write(c.agent, m)
	}
	if err != nil {
		c.end(fmt.Errorf("the agent: %w", err))
	}
}

// tell tells the agent whether it is connected, when that changed.
func (c *client) tell(s link.State) {
	s.Why = short(s.Why, link.MaxWhy)
	c.wmu.Lock()
	same := c.told != nil && *c.told == s
	c.told = &s
	c.wmu.Unlock()
	if same {
		return
	}
	if s.Up {
		c.log.Info("connected to the Upkeep server")
	} else {
		c.log.Warn("not connected to the Upkeep server: "+s.Why, "why", s.Why)
	}
	c.write(link.Msg{State: &s})
}

// wait is how long to wait before the attempt-th try to connect again: at random between ReconnectMin and a limit that
// is twice that at first, and doubles with each attempt, up to ReconnectMax. So agents that lost the server at the same
// moment, as when it restarts, do not all come back at the same moment.
func wait(s *link.Settings, attempt int, random func(time.Duration) time.Duration) time.Duration {
	top := s.ReconnectMin
	for range attempt + 1 {
		if top >= s.ReconnectMax/2 {
			top = s.ReconnectMax
			break
		}
		top *= 2
	}
	return s.ReconnectMin + random(top-s.ReconnectMin+1)
}

// session connects once, and passes messages on until the stream ends, the settings change, or ctx ends. It says whether
// the server welcomed the agent, and the new settings or why it ended.
func (c *client) session(ctx context.Context, s *link.Settings, settings chan *link.Settings, leases chan *link.Lease) (bool, *link.Settings, error) {
	if p := Problem(s); p != "" {
		return false, nil, errors.New("the agent's settings: " + p)
	}
	// What went wrong in the dial or the handshake, which gRPC says less plainly.
	var noted struct {
		sync.Mutex
		err    error
		signed bool // the server has the right key, and the agent signed for this machine's
	}
	note := func(err error) error {
		noted.Lock()
		defer noted.Unlock()
		if err != nil {
			noted.err = err
		} else {
			noted.signed = true
		}
		return err
	}
	why := func(up bool, err error) error {
		noted.Lock()
		defer noted.Unlock()
		switch {
		case status.Code(err) == codes.Unauthenticated:
			return refused{said(s, err)}
		case up:
		case noted.err != nil:
			return fmt.Errorf("the Upkeep server at %s: %w", s.Address, noted.err)
		case noted.signed && status.Code(err) == codes.Unavailable:
			// In TLS 1.3 the server looks at the agent's key after the agent thinks they are done, and it says no as it closes the
			// connection, which gRPC tells in one of several ways, some with a port that is another one each time.
			return refused{fmt.Errorf("the Upkeep server at %s closed the connection when it saw this machine's key: its list does not have it, or its log says why", s.Address)}
		}
		return said(s, err)
	}
	creds, err := c.credentials(s, note)
	if err != nil {
		return false, nil, err
	}
	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, note(err)
		}
		return conn, nil
	}
	// passthrough: the dialer looks the name up, so a name that cannot be found is said as plainly as a refused connection.
	conn, err := grpc.NewClient("passthrough:///"+s.Address, grpc.WithTransportCredentials(creds), grpc.WithContextDialer(dial),
		grpc.WithUserAgent("upkeep-connect/"+version.Version),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: s.Keepalive, Timeout: 20 * time.Second, PermitWithoutStream: true}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessage)))
	if err != nil {
		return false, nil, err
	}
	defer conn.Close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	defer func() {
		if n := c.odd.Unsaid(); n > 0 { // no later one said it
			c.log.Warn(fmt.Sprintf("the Upkeep server sent %d more messages that the agent does not take, before the stream ended; dropped", n), "count", n)
		}
	}()
	stream, err := upkeepv1.NewUpkeepClient(conn).Session(ctx)
	if err != nil {
		return false, nil, why(false, err)
	}
	hello := &upkeepv1.Hello{Name: s.Name, BootId: s.BootID, Version: version.Version, LastSeq: c.lastSeq.Load(), Config: config(s.Config)}
	if err := stream.Send(&upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Hello{Hello: hello}}); err != nil {
		_, err = stream.Recv() // which says why
		return false, nil, why(false, err)
	}
	in, failed := make(chan *upkeepv1.ServerMsg), make(chan error, 1)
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
	send := func(m *upkeepv1.AgentMsg) error { // nil, or why the stream ended
		if stream.Send(m) == nil {
			return nil
		}
		for { // Recv says why
			select {
			case <-in:
			case err := <-failed:
				return err
			}
		}
	}
	// The agent's last report, to a server that takes it.
	sendStatus := func() error {
		c.smu.Lock()
		st := c.status
		c.smu.Unlock()
		if st == nil {
			return nil
		}
		return send(&upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Status{Status: st}})
	}
	welcome := time.NewTimer(welcomeWithin)
	defer welcome.Stop()
	for up, takes := false, false; ; {
		select {
		case m := <-in:
			switch l := m.GetLease(); {
			case !up && m.GetWelcome() == nil:
				return false, nil, fmt.Errorf("the Upkeep server at %s does not say welcome", s.Address)
			case !up:
				up, takes = true, m.GetWelcome().GetTakesStatus()
				c.tell(link.State{Up: true})
				if !takes {
					continue
				}
				if err := sendStatus(); err != nil {
					return up, nil, why(up, err)
				}
			case l == nil:
				a, ok := toAgent(m)
				if !ok {
					return up, nil, fmt.Errorf("the Upkeep server at %s sent a message that upkeep-connect does not know", s.Address)
				}
				if err := a.Check(); err != nil {
					c.dropped("the Upkeep server sent what the agent does not take; dropped", "error", err)
					continue
				}
				c.write(a)
			default:
				if m := fromServer(s.Name, l); m != nil {
					c.write(link.Msg{Lease: m})
				} else {
					c.dropped("the Upkeep server sent a lease message for another agent, or too long; dropped", "to", short(l.To, 100))
				}
			}
		case m := <-c.answers:
			if !up {
				continue // the next Hello says the number
			}
			if err := send(m); err != nil {
				return up, nil, why(up, err)
			}
		case <-c.statuses:
			if !up || !takes {
				continue // sent after the next Welcome, if that takes it
			}
			if err := sendStatus(); err != nil {
				return up, nil, why(up, err)
			}
		case m := <-c.toServer:
			if !up {
				continue // the agent sends it again
			}
			if err := send(m); err != nil {
				return up, nil, why(up, err)
			}
		case l := <-leases:
			if !up {
				continue // nobody would get it yet
			}
			m := &upkeepv1.LeaseMsg{To: l.To, Body: l.Body, Key: l.Key, Sig: l.Sig}
			if err := stream.Send(&upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Lease{Lease: m}}); err != nil {
				for { // Recv says why
					select {
					case <-in:
					case err := <-failed:
						return up, nil, why(up, err)
					}
				}
			}
		case err := <-failed:
			return up, nil, why(up, err)
		case <-welcome.C:
			if !up {
				return false, nil, fmt.Errorf("the Upkeep server at %s did not say welcome within %s", s.Address, welcomeWithin)
			}
		case n := <-settings:
			if !same(n, s) {
				return up, n, nil
			}
		case <-ctx.Done():
			return up, nil, ctx.Err()
		}
	}
}

// fromServer is the lease message from the server that the agent gets, or nil if it is not for this agent, or too long.
// The agent checks it again, and its seal, as the server may have been anyone's.
func fromServer(name string, l *upkeepv1.LeaseMsg) *link.Lease {
	m := &link.Lease{To: l.To, Message: sealed.Message{Body: l.Body, Key: l.Key, Sig: l.Sig}}
	if l.To != name || m.TooLong() {
		return nil
	}
	return m
}

// said says in words why a stream ended, as gRPC tells it. What the server says goes to the agent's root process and
// the journal, so only so much of it, and only what can be printed.
func said(s *link.Settings, err error) error {
	st := status.Convert(err)
	switch {
	case errors.Is(err, io.EOF):
		return fmt.Errorf("the Upkeep server at %s ended the stream", s.Address)
	case st.Code() == codes.Unavailable && (strings.HasSuffix(st.Message(), "EOF") || strings.HasSuffix(st.Message(), "connection reset by peer")):
		// A reset is a close too, while something it had not read was still on its way.
		return fmt.Errorf("the Upkeep server at %s closed the connection", s.Address)
	case st.Code() == codes.Unavailable && strings.Contains(st.Message(), "keepalive"):
		return fmt.Errorf("the Upkeep server at %s stopped answering, and the connection is lost", s.Address)
	case st.Code() == codes.DeadlineExceeded:
		return fmt.Errorf("the Upkeep server at %s did not answer in time", s.Address)
	case st.Code() == codes.Unavailable && strings.Contains(st.Message(), "deadline exceeded"):
		// The connection was made, as the dial says nothing, and nothing came back over it.
		return fmt.Errorf("the Upkeep server at %s took the connection, and did not answer in time", s.Address)
	}
	return fmt.Errorf("the Upkeep server at %s: %s", s.Address, short(st.Message(), maxSaid))
}

// maxSaid is how much of what the server says about the end of a stream is passed on.
const maxSaid = 300

// short is s with what cannot be printed as '?', in at most max bytes.
func short(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, strings.ToValidUTF8(s, "?"))
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max-3], "") + "..."
}

// refused says that the server does not take this machine's key.
type refused struct{ error }

func (e refused) Unwrap() error { return e.error }

// same says whether two settings are the same.
func same(a, b *link.Settings) bool { return reflect.DeepEqual(a, b) }

// credentials show this machine's key, which the agent has, and take the server by its own. note hears how that went.
func (c *client) credentials(s *link.Settings, note func(error) error) (credentials.TransportCredentials, error) {
	mine, err := x509.ParseCertificate(s.Certificate)
	if err != nil {
		return nil, fmt.Errorf("the certificate around this machine's key: %w", err)
	}
	public, ok := mine.PublicKey.(*mldsa.PublicKey)
	if !ok {
		return nil, errors.New("the certificate around this machine's key has a key of another kind")
	}
	// Only once the server has shown that it has its key, which Go checks before it asks for this. So whoever takes this machine's connection
	// without it gets no signature.
	key := keys.Elsewhere{Key: public, Sign: func(hash []byte) ([]byte, error) {
		sig, err := c.sign(hash)
		return sig, note(err)
	}}
	return credentials.NewTLS(&tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: keys.Exchanges,
		Certificates:     []tls.Certificate{{Certificate: [][]byte{s.Certificate}, PrivateKey: key.Signer(), Leaf: mine}},
		ServerName:       s.Server,
		// Which certificate it is says nothing, as each machine makes its own: its key counts.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			name, key, err := keys.Shown(cs)
			switch {
			case err != nil:
				return note(fmt.Errorf("it is not one, or an older one: %w", err))
			case name != s.Server || !slices.Contains(s.ServerKeys, key):
				return note(fmt.Errorf("it says that it is %s, with the key %s, and this machine's list does not have that. On that machine, sudo upkeep-server key prints the right line",
					name, key.Short()))
			}
			return nil
		},
	}), nil
}

// sign has the agent sign this machine's part of a handshake.
func (c *client) sign(hash []byte) ([]byte, error) {
	select {
	case <-c.signed: // for a handshake that is over
	default:
	}
	c.write(link.Msg{Sign: &link.Sign{Hash: hash}})
	late := time.NewTimer(signWithin)
	defer late.Stop()
	for {
		select {
		case s := <-c.signed:
			switch {
			case !bytes.Equal(s.Hash, hash): // for another one
				continue
			case s.Why != "":
				return nil, errors.New("the agent does not sign for it: " + s.Why)
			}
			return s.Sig, nil
		case <-late.C:
			return nil, fmt.Errorf("the agent did not sign for it within %s", signWithin)
		}
	}
}

// toAgent is what the agent gets of a message from the server that is not a lease message, or false if it is none that the
// agent takes.
func toAgent(m *upkeepv1.ServerMsg) (link.Msg, bool) {
	switch {
	case m.GetRequest() != nil:
		q := m.GetRequest()
		return link.Msg{Request: &link.Request{Seq: q.GetSeq(), Job: q.GetJob(), BootID: q.GetBootId(), By: q.GetRequestedBy(),
			Reason: q.GetReason()}}, true
	case m.GetAbort() != nil:
		a := m.GetAbort()
		return link.Msg{Abort: &link.Abort{Run: a.GetRun(), By: a.GetRequestedBy(), Reason: a.GetReason()}}, true
	case m.GetAck() != nil:
		return link.Msg{Ack: &link.Ack{Run: m.GetAck().GetRun(), Upto: m.GetAck().GetUpto(), Unended: m.GetAck().GetUnended()}}, true
	}
	return link.Msg{}, false
}

// toServer is an answer or a run's messages from the agent, as the server gets them.
func toServer(m link.Msg) *upkeepv1.AgentMsg {
	if a := m.Answer; a != nil {
		return &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Answer{Answer: &upkeepv1.Answer{Seq: a.Seq, Job: a.Job, Run: a.Run,
			Refused: a.Refused, LastSeq: a.Last, StartedMs: a.Started}}}
	}
	r := &upkeepv1.RunMsgs{Run: m.Runs.Run, First: m.Runs.First, BeganMs: m.Runs.Began, ConfigSha256: hash(m.Runs.Config)}
	for _, x := range m.Runs.Msgs {
		msg := &upkeepv1.RunMsg{AtUnixMs: x.At}
		if x.Command > 0 {
			msg.Msg = &upkeepv1.RunMsg_Line{Line: &upkeepv1.OutputLine{Command: int32(x.Command), Text: x.Text}}
		} else {
			msg.Msg = &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Step: x.Step, Text: x.Text, Bad: x.Bad, Result: x.Result, By: x.By,
				Changed: x.Changed, Unblocks: x.Unblocks, Facts: facts(x.Facts), Lease: x.Lease}}
		}
		r.Msgs = append(r.Msgs, msg)
	}
	return &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Runs{Runs: r}}
}

// hash is a hash in hex as the server gets it, or none.
func hash(text string) []byte {
	b, _ := hex.DecodeString(text)
	return b
}

func facts(all []link.Fact) (out []*upkeepv1.Fact) {
	for _, f := range all {
		out = append(out, &upkeepv1.Fact{Key: f.Key, Value: f.Value, Before: f.Before})
	}
	return out
}

// statusOf is the agent's report, as the server gets it.
func statusOf(s *link.Status) *upkeepv1.AgentStatus {
	out := &upkeepv1.AgentStatus{MoreBlocked: uint32(s.MoreBlocked), RebootingSinceMs: s.Rebooting, NoLease: s.NoLease}
	for _, b := range s.Blocked {
		out.Blocked = append(out.Blocked, &upkeepv1.Blocked{Run: b.Run, Why: b.Why, SinceMs: b.Since, Step: b.Step})
	}
	if r := s.Reboot; r != nil {
		out.Reboot = &upkeepv1.PendingReboot{Run: r.Run, Step: r.Step, SinceMs: r.Since}
	}
	if l := s.Lease; l != nil {
		out.Lease = &upkeepv1.LeaseState{Run: l.Run, Held: l.Held, SinceMs: l.Since, Waits: l.Waits}
	}
	for _, a := range s.Again {
		out.Again = append(out.Again, &upkeepv1.StartsAgain{Job: a.Job, FromMs: a.From, Run: a.Run})
	}
	return out
}

// config is what the Hello tells the server of the agent's config, as the agent gave it (decision 44).
func config(c *link.AgentConfig) *upkeepv1.AgentConfig {
	if c == nil {
		return nil
	}
	out := &upkeepv1.AgentConfig{Group: c.Group, Members: c.Members, BootTimeoutMs: c.BootTimeout.Milliseconds(), TimeZone: c.TimeZone,
		TooMany: c.TooMany, File: c.File, PeerCheck: c.PeerCheck, SharedCheck: c.SharedCheck, MemberKeys: c.MemberKeys, RebootWindow: c.RebootWindow, FileSha256: hash(c.FileHash)}
	for _, j := range c.Jobs {
		job := &upkeepv1.JobInfo{Name: j.Name, Remote: j.Remote, Lease: j.Lease, Reboot: j.Reboot, RemoteWindow: j.RemoteWindow,
			RemoteMinIntervalMs: j.RemoteMinInterval.Milliseconds()}
		for _, st := range j.Steps {
			job.Steps = append(job.Steps, &upkeepv1.JobStep{Name: st.Name, Lease: st.Lease, Reboot: st.Reboot, NoReturn: st.NoReturn})
		}
		out.Jobs = append(out.Jobs, job)
	}
	return out
}
