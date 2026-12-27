// Package server is the Upkeep server as far as it is built: it knows its list of machines, and passes lease messages from
// one to another (decision 39). It can neither make nor read one: each is sealed by its sender, and checked by its
// receiver (decision 38). So a hijacked server can delay, drop or repeat them, which the protocol allows for (decision
// 31), and no more.
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/promtext"
	"github.com/kabsdk/upkeep/internal/sealed"
	"github.com/kabsdk/upkeep/internal/setup"
	"github.com/kabsdk/upkeep/internal/version"
	"github.com/kabsdk/upkeep/internal/zone"
)

// Limits on what an agent sends.
const (
	maxMessage  = 256 << 10        // the longest message that the server reads
	maxHeaders  = 16 << 10         // of a stream's headers
	helloWithin = 30 * time.Second // after the stream begins
	queue       = 64               // messages that wait for one agent; more are dropped
	perSecond   = 20               // lease messages that an agent may send each second, after a burst of
	burst       = 100
	idle        = 5 * time.Minute // a connection without a stream is closed after this
	refusals    = 10              // refused connections that are logged each minute; the rest are counted
	refusedMost = 30              // and those that are logged once an hour
	perMinute   = 10              // lines a minute of one kind that one agent, token or person can cause; the rest are counted
	agentEach   = 4               // connections of one agent that keep their place, as one that a newer one replaced has its lastWord
)

// Server passes lease messages on between the agents in its list.
type Server struct {
	upkeepv1.UnimplementedUpkeepServer
	cfg     *Config
	machine setup.Machine
	log     *slog.Logger
	now     func() time.Time
	list    atomic.Pointer[roster] // whom it lets in. Another takes its place with mu held
	listing sync.Mutex             // held during a look at the file that it comes from
	cert    tls.Certificate        // with its key
	other   tls.Certificate        // for programs on the people port that cannot check that one
	// Every so often the server reads the list of machines and the people port's certificate again, and says what it dropped.
	every     time.Duration
	settle    time.Duration // between two looks at a list that changed
	hello     time.Duration // how long it waits for an agent's Hello
	store     Store
	news      news
	following following     // the runs that each token and person follows now
	requests  following     // the requests that they have open now
	finding   chan struct{} // a place for each that looks for something in the output
	trying    chan struct{} // a place for each that asks what a change of the schedules would do
	ahead     chan struct{} // a place for each that asks what the schedules are about to do
	sched     *scheduler
	loc       *time.Location // the server's time zone, in which schedules run
	zone      string         // its name
	// Where the server writes its metrics, or nowhere if it is empty (UseMetricsFile), and a poke to write them soon.
	metricsFile string
	metricsPoke chan struct{}
	metricsGone promtext.Gone
	in          *signIn // how people sign in to the page, if they can
	stopping    atomic.Bool

	mu        sync.Mutex
	listed    listState                    // how it is with that file
	fresh     bool                         // no agent was there before this server's start
	conns     map[string]*agentConn        // each agent's connection
	started   time.Time                    // when New made it
	gone      map[string]went              // when each agent's stream ended, since the server started
	came      map[string]time.Time         // when each agent first connected, since the server started
	boots     map[string]string            // the boot that each agent was in, as its last Hello said
	held      map[string]Held              // the agents that are paused or quarantined; nil until the store has been read
	holding   sync.Mutex                   // held while one of them changes
	noted     map[string]noted             // how many entries each agent's connection has in the feed, lately
	asides    map[string]noted             // how many runs of each agent it put aside, lately (see putAside)
	days      map[string]*day              // what it kept of each agent's runs, lately (see keep)
	unsaved   map[string]bool              // the agents whose quarantine is not written down yet
	pairs     map[string][]Pair            // the keys that each agent has had; nil until the store has been read. Another list takes its place, with holding held too
	outs      map[keys.Hash][]setup.PutOut // those of them that are out, with whose they were; nil until somebody asks: see out
	unnoted   map[string]bool              // those of whom that is not written down yet
	unsaid    []Entry                      // what the feed gets with it
	unwritten bool                         // and that the log has said so
	people    *peopleCert                  // the people port's own certificate, if people.tls names one
	// The stamps of people.tls's files when they had a certificate that was not good yet, which is said once.
	peopleSoon [2]stamp
	sessions   map[string]*session
	lost       map[string]unanswered   // by agent
	asked      map[string]asked        // by agent
	names      map[string]*name        // what the server knows of each name that has connected
	configs    map[string]*AgentConfig // what each agent last said of its config
	statuses   map[string]*agentStatus // what each agent last said of its state, since the server started
	said       map[string]string       // why the server has nothing of an agent's config, when it knows
	refused    journal.Few             // connections on the agents' port
	hourly     journal.Few             // and those that turned has
	nameless   map[string]*turned      // whoever refused the server, and so gave no name, as name.turned
	turnedAway map[string]Refusal      // whom the list does not let in, by the name that they gave
	places     *places                 // on the agents' port, while it is open
	strangers  journal.Few             // what the people port says of somebody who has shown nothing
	callers    map[string]*callerLines // what it says it refused each token and person, by caller.key
	changes    map[string]*allowance   // what each of them may still ask for: see mayAsk
	waited     [2]int                  // connections that waited for a place, on each port
	peopleMost int                     // the places on the people port
	root       uint32                  // the user ID that root's socket takes: 0, but in tests
}

// The ports, as waited has them.
const (
	agentsPort = iota
	peoplePort
)

// stamp tells whether a file has changed.
type stamp struct {
	mod  time.Time
	size int64
}

// went is when an agent's stream ended. If another connection took its place, the server had not noticed that it was away.
type went struct {
	at    time.Time
	newer bool
}

// name is what the server keeps of an agent across its connections and streams.
type name struct {
	tokens  float64
	filled  time.Time
	dropped int
	last    string // why the last one was dropped
	// How often the agent was refused since that was logged, and when it was.
	refused   int
	refusedAt time.Time
	accepted  time.Time          // when the server accepted its newest connection of those that finished their handshake
	turned    map[string]*turned // whoever came in this name and was not let in, by the reason and their address
	over      time.Time          // when the log said what was left of those because the agent connected
	said      [2]journal.Few     // the lines about it that it can cause without end, by their kind
}

// turned is one of them, or all those beyond turnedKept: how often that was since it was logged, when it was, and the last of them.
type turned struct {
	at        time.Time
	times     int
	agent     string
	from, why string
	many      bool // these are all those beyond
}

// The kinds of lines about an agent that agentSays counts. Two, so that a connection that comes and goes does not hide that the
// agent's messages cannot be stored.
const (
	aboutMessages = iota // its runs' messages could not be stored, or came after a gap
	aboutStream          // it connected, its stream ended, and what the server cannot use of its Hello and its state
)

// callerLines counts the lines about what a token or a person was refused.
type callerLines struct {
	journal.Few
	who caller
}

// session is one agent's stream.
type session struct {
	name   string
	bootID string // as its Hello says
	asking asking
	conn   *agentConn
	from   string // the address it connected from
	since  time.Time
	out    chan *upkeepv1.ServerMsg
	ctx    context.Context
	end    context.CancelCauseFunc
	warned bool // whether the server warned of a state of the agent's that it could not use; under Server.mu
}

// files are those that a config names, as the server has them after load.
type files struct {
	secret  string // the sign-in's client secret, if it has one
	secret2 string // the secret of the client that asks for a second factor, if it has one
	people  *peopleCert
}

// peopleCert is the people port's own certificate, as people.tls names it, and when its files were read.
type peopleCert struct {
	cert   tls.Certificate
	stamps [2]stamp
}

// readPeopleCert reads the people port's certificate and its key, as f checks them, and checks that one is for the
// other. Whether the certificate is good now is peopleDates': only browsers use it, so one that has expired does not
// keep the server from serving agents.
func readPeopleCert(t *PeopleTLS, f agentconfig.Files, now time.Time) (*peopleCert, string, error) {
	var stamps [2]stamp
	for i, path := range []string{t.Cert, t.Key} {
		if fi, err := os.Stat(path); err == nil {
			stamps[i] = stamp{fi.ModTime(), fi.Size()}
		}
	}
	cert, err := f.ReadFile(t.Cert)
	if err != nil {
		return nil, "cert", err
	}
	key, err := f.ReadKey(t.Key)
	if err != nil {
		return nil, "key", err
	}
	pair, err := tls.X509KeyPair(cert, key)
	if err != nil {
		which, err := whyNoPair(t, cert, key)
		return nil, which, err
	}
	return &peopleCert{cert: pair, stamps: stamps}, "", nil
}

// whyNoPair says which of the two files the server cannot use. The error of tls.X509KeyPair has text from them, which the server's user may
// have written, and root reads this in a terminal.
func whyNoPair(t *PeopleTLS, cert, key []byte) (which string, why error) {
	first := inPEM(cert, "CERTIFICATE")
	if _, err := x509.ParseCertificate(first); err != nil {
		return "cert", fmt.Errorf("%s has no certificate that the Upkeep server can use, in PEM", t.Cert)
	}
	der := inPEM(key, "PRIVATE KEY")
	_, err1 := x509.ParsePKCS1PrivateKey(der)
	_, err2 := x509.ParsePKCS8PrivateKey(der)
	if _, err3 := x509.ParseECPrivateKey(der); err1 != nil && err2 != nil && err3 != nil {
		return "key", fmt.Errorf("%s has no private key that the Upkeep server can use, in PEM and without a password", t.Key)
	}
	return "cert", fmt.Errorf("%s is not the certificate of the key in %s", t.Cert, t.Key)
}

// inPEM is what the first block of that kind has, such as an EC PRIVATE KEY's for PRIVATE KEY.
func inPEM(data []byte, kind string) []byte {
	for b, rest := pem.Decode(data); b != nil; b, rest = pem.Decode(rest) {
		if b.Type == kind || strings.HasSuffix(b.Type, " "+kind) && kind == "PRIVATE KEY" {
			return b.Bytes
		}
	}
	return nil
}

// peopleDates says why the people port's certificate is not good now, if it is not.
func peopleDates(leaf *x509.Certificate, now time.Time) error {
	switch {
	case now.Before(leaf.NotBefore):
		return fmt.Errorf("it is good only from %s", leaf.NotBefore.UTC().Format(time.DateTime+" MST"))
	case !now.Before(leaf.NotAfter):
		return fmt.Errorf("it expired on %s", leaf.NotAfter.UTC().Format(time.DateTime+" MST"))
	}
	return nil
}

// load reads the files that a config names, as f checks them: the people port's certificate, and the sign-in's client secrets. Each problem
// is said at its key in the config. missing are those of them that are not there.
func load(cfg *Config, f agentconfig.Files, now time.Time) (l files, problems, missing []string) {
	problem := func(key, path string, err error) {
		msg := fmt.Sprintf("%s: %v", key, err)
		if !strings.Contains(msg, path) {
			msg = fmt.Sprintf("%s: %s: %v", key, path, err)
		}
		if errors.Is(err, agentconfig.ErrNotExist) {
			missing = append(missing, msg)
		} else {
			problems = append(problems, msg)
		}
	}
	if cfg.People != nil && cfg.People.TLS != nil {
		p, which, err := readPeopleCert(cfg.People.TLS, f, now)
		if err != nil {
			problem("people.tls."+which, map[string]string{"cert": cfg.People.TLS.Cert, "key": cfg.People.TLS.Key}[which], err)
		}
		l.people = p
	}
	if cfg.People != nil && cfg.People.SignIn != nil {
		in := cfg.People.SignIn
		read := func(key, path string) (secret string) {
			if data, err := f.ReadKey(path); err != nil {
				problem(key, path, err)
			} else if secret = strings.TrimSpace(string(data)); secret == "" || strings.ContainsAny(secret, "\r\n") {
				problem(key, path, errors.New("it is not the client's secret on one line"))
			}
			return secret
		}
		l.secret = read("people.sign_in.client_secret_file", in.ClientSecretFile)
		if two := in.SecondFactor; two != nil && two.ClientID != "" {
			l.secret2 = read("people.sign_in.second_factor.client_secret_file", two.ClientSecretFile)
		}
	}
	return l, problems, missing
}

// New reads the server's key and the files that its config names, as m checks them. Without any of them it cannot serve. Without its list
// of machines it can, though no agent can connect.
func New(cfg *Config, m setup.Machine, now func() time.Time, log *slog.Logger) (*Server, error) {
	l, problems, missing := load(cfg, m.Files, now())
	all := append(missing, problems...)
	id := m.Identity(cfg.Name)
	if id.Key == nil {
		all = append([]string{id.KeyWhy.Error()}, all...)
	}
	if len(all) > 0 {
		return nil, errors.New(strings.Join(all, "\n"))
	}
	cert, err := id.Key.Certificate()
	other, err2 := id.Key.OtherCertificate()
	if err := errors.Join(err, err2); err != nil {
		return nil, err
	}
	return newServer(cfg, m, l, cert, other, now, log), nil
}

func newServer(cfg *Config, m setup.Machine, l files, cert, other tls.Certificate, now func() time.Time, log *slog.Logger) *Server {
	s := &Server{cfg: cfg, machine: m, log: log, now: now, every: 30 * time.Second, settle: time.Second, hello: helloWithin,
		store: NewMemoryStore(), loc: time.Local, zone: zone.Name(), configs: map[string]*AgentConfig{}, said: map[string]string{},
		metricsPoke: make(chan struct{}, 1), started: now(), gone: map[string]went{}, noted: map[string]noted{}, asides: map[string]noted{},
		came: map[string]time.Time{}, boots: map[string]string{}, finding: make(chan struct{}, finders), trying: make(chan struct{}, finders), ahead: make(chan struct{}, finders), peopleMost: peoplePlaces,
		sessions: map[string]*session{}, conns: map[string]*agentConn{}, statuses: map[string]*agentStatus{}, unnoted: map[string]bool{}, names: map[string]*name{}, lost: map[string]unanswered{}, asked: map[string]asked{},
		people: l.people, cert: cert, other: other}
	s.list.Store(newRoster(nil))
	r, st := s.readList()
	if r != nil {
		s.list.Store(r)
	}
	s.listed = st
	if cfg.People != nil && cfg.People.SignIn != nil {
		s.in = newSignIn(cfg.People.SignIn, l.secret, l.secret2, log, now)
		s.in.few = s.strangerSays
		s.in.tokens, s.in.names = map[string]bool{}, s.store
		for _, t := range cfg.People.Tokens {
			s.in.tokens[alike(t.Name)], s.in.tokens[looks(t.Name)] = true, true
		}
	}
	if l.people != nil {
		if err := peopleDates(l.people.cert.Leaf, now()); err != nil {
			log.Error("people.tls.cert: "+err.Error()+"; browsers refuse it, and the people port shows it until it is renewed",
				"key", "people.tls.cert")
		}
	}
	s.sched = newScheduler(s, s.store, log, now, s.loc)
	s.sched.zone = s.zone
	s.sched.changed = s.metricsChanged
	return s
}

// refuse says that a connection was refused, for the first few each minute. The rest are counted, and said by report.
func (s *Server) refuse(from string, err error) {
	s.mu.Lock()
	say := s.refused.Take(s.now(), refusals)
	s.mu.Unlock()
	if say {
		s.log.Warn("refused a connection from "+from, "from", from, "error", err)
	}
}

// agentSays says whether one more line of this kind about an agent may go into the log now. Only for lines that say that
// something was refused, failed or changed by itself: one that says what somebody asked for, or what was done, is always written.
func (s *Server) agentSays(agent string, kind int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nameOf(agent).said[kind].Take(s.now(), perMinute)
}

// callerSays says whether one more line about what a token or a person was refused may go into the log.
func (s *Server) callerSays(who caller) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.callers[who.key()]
	if c == nil {
		if s.callers == nil {
			s.callers = map[string]*callerLines{}
		}
		c = &callerLines{who: who}
		s.callers[who.key()] = c
	}
	return c.Take(s.now(), perMinute)
}

// allowance is how much somebody may still ask for: so many at once, and then so many a minute.
type allowance struct {
	left   float64
	filled time.Time
	rate   rate
}

type rate struct{ atOnce, aMinute float64 }

// What one token or person may ask for on the people port. Each change is a line or more in the log, always, so there are only so many of
// them; and of runs and aborts, of one agent, fewer than the agent takes of everybody (decision 40), so that nobody uses up the others'.
var (
	anyChange = rate{300, 120}
	ofOneRun  = rate{20, 10}
)

func (a *allowance) take(now time.Time) bool {
	if since := now.Sub(a.filled); since > 0 {
		a.left = min(a.rate.atOnce, a.left+since.Minutes()*a.rate.aMinute)
	}
	a.filled = now
	if a.left < 1 {
		return false
	}
	a.left--
	return true
}

// mayAsk says whether a token or a person may ask for one more change, or for one more of about, such as an agent's runs.
func (s *Server) mayAsk(who caller, about string, r rate) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := who.key() + "\x00" + about
	a := s.changes[key]
	if a == nil {
		if s.changes == nil {
			s.changes = map[string]*allowance{}
		}
		a = &allowance{left: r.atOnce, filled: s.now(), rate: r}
		s.changes[key] = a
	}
	return a.take(s.now())
}

// strangerSays says whether one more line about somebody who has shown nothing on the people port may go into the log.
func (s *Server) strangerSays() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.strangers.Take(s.now(), refusals)
}

// waits counts a connection that waits for a place on a port, as each is taken by one that has shown who it is.
func (s *Server) waits(port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waited[port]++
}

// refuseAgent logs that an agent with its right key was refused: once a minute for each, so that neither it nor a stranger's connections
// hide another's.
func (s *Server) refuseAgent(agent, from, why string) {
	s.mu.Lock()
	n, now := s.nameOf(agent), s.now()
	n.refused++
	times := n.refused
	if !n.refusedAt.IsZero() && now.Sub(n.refusedAt) < time.Minute {
		s.mu.Unlock()
		return
	}
	n.refusedAt, n.refused = now, 0
	s.mu.Unlock()
	s.log.Warn(fmt.Sprintf("%s %s; refused", agent, why), "agent", agent, "from", from, "times", times)
}

// nameOf is what the server knows of a name. s.mu is held.
func (s *Server) nameOf(who string) *name {
	n := s.names[who]
	if n == nil {
		if s.names == nil {
			s.names = map[string]*name{}
		}
		n = &name{tokens: burst}
		s.names[who] = n
	}
	return n
}

// Serve takes agents on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	g := grpc.NewServer(grpc.Creds(byKey{credentials.NewTLS(s.agentsTLS()), s}), grpc.MaxRecvMsgSize(maxMessage),
		grpc.MaxHeaderListSize(maxHeaders), grpc.MaxConcurrentStreams(2), grpc.ConnectionTimeout(10*time.Second),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: time.Minute, Timeout: 20 * time.Second, MaxConnectionIdle: idle}))
	upkeepv1.RegisterUpkeepServer(g, s)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// A restore is not in the unit's journal, which is the audit log. It left the feed's newest entry, and the first start after it says
	// that in the log.
	if last, err := s.store.LastEntry(); err == nil && last.By == RestoredBy && last.Text == putBack {
		s.log.Warn(fmt.Sprintf("the first start since %s %s, on %s: %s", RestoredBy, putBack,
			time.UnixMilli(last.At).In(s.loc).Format("2006-01-02 15:04"), last.Reason), "by", RestoredBy)
	}
	s.mu.Lock()
	s.places = newPlaces(l, placesFor(s.list.Load()), func(from string) { s.refuse(from, errPlace) }, func() { s.waits(agentsPort) })
	s.places.each = agentEach
	s.mu.Unlock()
	if err := s.startSchedules(ctx); err != nil {
		return err
	}
	go s.watch(ctx)
	if s.metricsFile != "" {
		go s.writeMetrics(ctx)
	}
	s.note(Entry{Kind: actConnection, Text: "the Upkeep server started, version " + version.Version})
	go s.noteStart(ctx)
	go s.forgetDaily(ctx)
	go func() {
		<-ctx.Done()
		s.stopping.Store(true) // the streams that end now are not news
		g.Stop()
	}()
	err := g.Serve(s.places)
	if ctx.Err() != nil {
		s.log.Info("the Upkeep server stops")
		return nil
	}
	return err
}

// Session is one agent's stream: a Hello, then lease messages both ways until either side ends it.
func (s *Server) Session(stream upkeepv1.Upkeep_SessionServer) (err error) {
	ctx := stream.Context()
	p, _ := peer.FromContext(ctx)
	conn, ok := p.AuthInfo.(*agentConn)
	if !ok {
		return status.Error(codes.Unauthenticated, "no key")
	}
	name, from := conn.name, conn.from
	if err := s.admits(conn); err != nil {
		conn.end(err)
		return err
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
	case <-conn.ctx.Done():
		return endedBy(conn.ctx)
	case <-time.After(s.hello):
		return status.Errorf(codes.DeadlineExceeded, "no Hello within %s", s.hello)
	}
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first message is not a Hello")
	}
	if hello.GetName() != name {
		return status.Errorf(codes.PermissionDenied, "the Hello is from %q, and the key %s's", short(hello.GetName()), name)
	}
	if err := s.admits(conn); err != nil { // it may have been quarantined since its stream began
		return err
	}
	if err := stream.Send(&upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Welcome{Welcome: &upkeepv1.Welcome{Version: version.Version, TakesStatus: true}}}); err != nil {
		return err
	}
	sess := s.open(ctx, conn, hello)
	if sess == nil { // since admits: a quarantine has begun, perhaps before the connection has heard why it ends
		if err := s.admits(conn); err != nil {
			return err
		}
		return endedBy(conn.ctx)
	}
	defer func() { s.close(sess, err) }()
	s.heard(name, hello)
	if s.agentSays(name, aboutStream) {
		s.log.Info(fmt.Sprintf("%s connected", name), "agent", name, "from", from, "boot", short(hello.GetBootId()), "version", short(hello.GetVersion()))
	}
	s.noteCame(name, hello.GetBootId(), hello.GetVersion())
	s.remind(sess)
	go s.send(sess, stream)
	for {
		select {
		case m := <-in:
			switch {
			case sess.ctx.Err() != nil: // as when it was quarantined: nothing that it says counts any more
			case m.GetLease() != nil:
				s.relay(sess, m.GetLease())
			case m.GetAnswer() != nil:
				sess.answered(m.GetAnswer())
			case m.GetRuns() != nil:
				if err := s.stored(sess, m.GetRuns()); err != nil {
					return status.Error(codes.InvalidArgument, err.Error())
				}
			case m.GetStatus() != nil:
				s.reported(sess, m.GetStatus())
			default:
				return status.Error(codes.InvalidArgument, "a message of a kind that the Upkeep server does not take")
			}
		case err := <-failed:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		case <-sess.ctx.Done():
			return endedBy(sess.ctx)
		}
	}
}

// endedBy says to the agent why the server ended its stream. Unauthenticated tells it that the server does not take its key any more.
func endedBy(ctx context.Context) error {
	why, code := context.Cause(ctx), codes.Unavailable
	if errors.Is(why, errPutOut) {
		code = codes.Unauthenticated
	} else if why == nil {
		why = errors.New("the Upkeep server does not let it in now")
	}
	return status.Error(code, why.Error())
}

// startSchedules reads what the agents last said of their configs, and starts the schedules (decision 44).
func (s *Server) startSchedules(ctx context.Context) error {
	configs, err := s.store.Configs()
	if err != nil {
		return fmt.Errorf("cannot read what the agents said of their configs: %w", err)
	}
	held, err := s.store.Held()
	if err != nil {
		return fmt.Errorf("cannot read which agents are paused or quarantined: %w. If the database is broken, put a copy back: sudo upkeep-server restore FILE", err)
	}
	pairs, err := s.store.Pairs()
	if err != nil {
		return fmt.Errorf("cannot read which keys the agents have had: %w. If the database is broken, put a copy back: sudo upkeep-server restore FILE", err)
	}
	s.mu.Lock()
	for a, c := range configs {
		if _, heard := s.configs[a]; s.list.Load().has(a) && !heard {
			s.configs[a] = c
		}
	}
	s.mu.Unlock()
	s.firstList(held, pairs, len(configs) > 0)
	return s.sched.start(ctx)
}

// send sends what comes for an agent, until its stream ends. An agent that does not read holds up only this.
func (s *Server) send(sess *session, stream upkeepv1.Upkeep_SessionServer) {
	for {
		select {
		case m := <-sess.out:
			if err := stream.Send(m); err != nil {
				sess.end(err)
				return
			}
		case <-sess.ctx.Done():
			return
		}
	}
}

// asText is what somebody else said, with a ? for what is not shown as itself, such as a control character, or not shown at all.
func asText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) && !unseen(r) {
			return r
		}
		return '?'
	}, s)
}

// short is what the server logs of text that an agent or a stranger says.
func short(s string) string {
	s = asText(s)
	if r := []rune(s); len(r) > 64 {
		return string(r[:64]) + "..."
	}
	return s
}

// open takes an agent's stream, or gives nil if the server has ended its connection since the stream began. An older stream ends.
func (s *Server) open(ctx context.Context, conn *agentConn, hello *upkeepv1.Hello) *session {
	name := conn.name
	ctx, end := context.WithCancelCause(ctx)
	sess := &session{name: name, bootID: hello.GetBootId(), conn: conn, from: conn.from, since: s.now(), out: make(chan *upkeepv1.ServerMsg, queue),
		ctx: ctx, end: end}
	sess.asking = newAsking(hello.GetLastSeq())
	s.mu.Lock()
	if s.held[name].Quarantined != nil || s.outOf(name, conn.key) != nil || conn.ctx.Err() != nil {
		s.mu.Unlock()
		end(nil)
		return nil
	}
	old := s.sessions[name]
	s.sessions[name] = sess
	delete(s.statuses, name) // it says its state again on this stream
	s.mu.Unlock()
	if old != nil {
		old.end(fmt.Errorf("a newer stream of %s, from %s, took its place", name, conn.from))
	}
	return sess
}

func (s *Server) close(sess *session, err error) {
	s.mu.Lock()
	cause := context.Cause(sess.ctx) // before it is ended here
	latest, newer := s.sessions[sess.name] == sess, errors.Is(cause, errNewer)
	if latest {
		delete(s.sessions, sess.name)
		s.gone[sess.name] = went{s.now(), newer}
	}
	st := s.statuses[sess.name]
	s.mu.Unlock()
	sess.end(nil)
	why := "it ended it"
	said := plainEnd
	switch {
	case errors.Is(cause, context.Canceled), status.Code(err) == codes.Canceled: // as at each restart of the agent
		why = "the connection ended"
	case err != nil:
		why = status.Convert(err).Message()
		said += ": " + why
	case cause != nil:
		why = cause.Error()
		said += ": " + why
	}
	if s.agentSays(sess.name, aboutStream) {
		s.log.Info(fmt.Sprintf("%s's stream ended: %s", sess.name, why), "agent", sess.name, "why", why)
	}
	switch {
	case s.stopping.Load(), !latest, newer: // the server stops; or a newer stream took its place, or a newer connection
	case st != nil && st.rebooting != 0:
		s.noteConnection(Entry{Agent: sess.name, Text: "went down for its reboot"})
	default:
		s.noteConnection(Entry{Agent: sess.name, Text: said})
	}
}

// lostSince is since when an agent has had no stream, in Unix milliseconds: when its last one ended, or when the server
// started.
func (s *Server) lostSince(agent string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.gone[agent]; ok {
		return t.at.UnixMilli()
	}
	return s.started.UnixMilli()
}

// wasHere says whether an agent had a stream since the server started.
func (s *Server) wasHere(agent string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, came := s.came[agent]
	return came
}

// relay passes a lease message on to the agent it is for, if that one is connected. Otherwise it is dropped: the protocol
// asks again (decision 31), and a message that was kept would only be older. One for an agent that is not connected is
// dropped without a word, as that is how it is while a member reboots.
func (s *Server) relay(from *session, m *upkeepv1.LeaseMsg) {
	now := s.now()
	why := ""
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[from.name].Quarantined != nil || from.ctx.Err() != nil {
		return
	}
	n := s.nameOf(from.name)
	switch {
	case !n.take(now):
		why = fmt.Sprintf("it sends more than %d a second", perSecond)
	case sealed.Message{Body: m.Body, Key: m.Key, Sig: m.Sig}.TooLong():
		why = "it is too long"
	case m.To == from.name:
		why = "it is for its sender"
	case !s.list.Load().has(m.To):
		why = fmt.Sprintf("it is for %q, which is not in the list of machines", short(m.To))
	default:
		to := s.sessions[m.To]
		if to == nil {
			return
		}
		select {
		// Only what the server knows, which TooLong has measured: a field that a newer agent adds comes with a newer server.
		case to.out <- &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Lease{Lease: &upkeepv1.LeaseMsg{To: m.To, Body: m.Body, Key: m.Key, Sig: m.Sig}}}:
			return
		default:
			why = fmt.Sprintf("%s does not take its messages fast enough", m.To)
		}
	}
	n.dropped++
	n.last = why
}

// take takes one of the agent's tokens, if it has one. They are the agent's, whichever of its streams it sends on.
func (n *name) take(now time.Time) bool {
	if !n.filled.IsZero() {
		n.tokens = min(burst, n.tokens+now.Sub(n.filled).Seconds()*perSecond)
	}
	n.filled = now
	if n.tokens < 1 {
		return false
	}
	n.tokens--
	return true
}

// watch looks at the list of machines and at the people port's certificate, and says what was dropped, every so often.
func (s *Server) watch(ctx context.Context) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.lookAtList()
			s.lookPeople()
			s.saveHeld()
			s.saveKeys()
			s.report()
		}
	}
}

// lookPeople reads the people port's certificate again if its files changed, such as when it was renewed. One that
// cannot be used is said once, and the port goes on with the one it had.
func (s *Server) lookPeople() {
	if s.cfg.People == nil || s.cfg.People.TLS == nil {
		return
	}
	t := s.cfg.People.TLS
	var now [2]stamp
	for i, path := range []string{t.Cert, t.Key} {
		if fi, err := os.Stat(path); err == nil {
			now[i] = stamp{fi.ModTime(), fi.Size()}
		}
	}
	s.mu.Lock()
	old := s.people
	s.mu.Unlock()
	if old != nil && now == old.stamps {
		return
	}
	p, which, err := readPeopleCert(t, s.machine.Files, s.now())
	if err == nil && s.now().Before(p.cert.Leaf.NotBefore) {
		// Good only from a little later, as when the CA's clock is ahead: it is read again at each look until then, and
		// said once.
		s.mu.Lock()
		said := s.peopleSoon == now
		s.peopleSoon = now
		s.mu.Unlock()
		if !said {
			s.log.Warn("people.tls changed to a certificate that is good only from "+p.cert.Leaf.NotBefore.UTC().Format(time.DateTime+" MST")+
				"; the people port goes on with the one it had until then", "key", "people.tls.cert")
		}
		return
	}
	if err == nil {
		which, err = "cert", peopleDates(p.cert.Leaf, s.now())
	}
	if err != nil {
		s.mu.Lock()
		if s.people != nil {
			s.people = &peopleCert{cert: s.people.cert, stamps: now} // said once, until they change again
		}
		s.mu.Unlock()
		s.log.Error("people.tls changed, and cannot be used; the people port goes on with the certificate it had",
			"key", "people.tls."+which, "error", err)
		return
	}
	s.mu.Lock()
	s.people = p
	s.mu.Unlock()
	s.log.Info(fmt.Sprintf("read the people port's certificate again; it is good until %s", p.cert.Leaf.NotAfter.UTC().Format(time.DateTime+" MST")))
	s.metricsChanged()
}

// peopleCertificate is what the people port shows: the certificate that people.tls names, or else the server's own key, of the kind that the
// other end can check.
func (s *Server) peopleCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.people != nil {
		return &s.people.cert, nil
	}
	if hello.SupportsCertificate(&s.cert) != nil {
		return &s.other, nil
	}
	return &s.cert, nil
}

// report says what was dropped since the last time, and how many lines did not go into the log, by who caused them.
func (s *Server) report() {
	type drop struct {
		who, last string
		count     int
	}
	var drops []drop
	type line struct{ text, key, who string }
	var more []line
	var left []turned
	s.mu.Lock()
	for who, n := range s.names {
		left = append(left, s.turnedLeft(n.turned, s.now())...)
		if n.dropped > 0 {
			drops = append(drops, drop{who, n.last, n.dropped})
			n.dropped = 0
		}
		for kind, about := range []string{"its runs' messages", "its connection"} {
			if u := n.said[kind].Unsaid(); u > 0 {
				more = append(more, line{fmt.Sprintf("%s: %s about %s, which are not in the log one by one", who, count(u, "more line"), about), "agent", who})
			}
		}
		if !s.list.Load().has(who) && s.conns[who] == nil {
			delete(s.names, who)
		}
	}
	left = append(left, s.turnedLeft(s.nameless, s.now())...)
	for key, c := range s.callers {
		if u := c.Unsaid(); u > 0 {
			more = append(more, line{fmt.Sprintf("%s refused %s %s, which are not in the log one by one", c.who.at(), c.who.name, count(u, "more request")),
				c.who.kind(), c.who.name})
		} else if s.now().Sub(c.Since()) >= time.Hour {
			delete(s.callers, key)
		}
	}
	for key, a := range s.changes {
		if s.now().Sub(a.filled) >= time.Hour { // it is full again
			delete(s.changes, key)
		}
	}
	unsaid := s.refused.Unsaid() + s.hourly.Unsaid()
	strangers, waited := s.strangers.Unsaid(), s.waited
	s.waited = [2]int{}
	s.mu.Unlock()
	s.logTurned(left...)
	for _, d := range drops {
		s.log.Warn(fmt.Sprintf("dropped %s from %s; the last because %s", count(d.count, "lease message"), d.who, d.last),
			"agent", d.who, "count", d.count, "last", d.last)
	}
	slices.SortFunc(more, func(a, b line) int { return strings.Compare(a.text, b.text) })
	for _, m := range more {
		s.log.Warn(m.text, m.key, m.who)
	}
	if unsaid > 0 {
		s.log.Warn(fmt.Sprintf("refused %s, which are not in the log one by one", count(unsaid, "more connection")), "count", unsaid)
	}
	if strangers > 0 {
		s.log.Warn(fmt.Sprintf("the people port refused somebody who has shown no token and no session %s, which are not in the log one by one",
			count(strangers, "more time")), "count", strangers)
	}
	for i, port := range []string{"agents'", "people"} {
		if waited[i] > 0 {
			s.log.Warn(fmt.Sprintf("%s to the %s port had to wait: every place there was taken by one that has shown who it is",
				count(waited[i], "connection"), port), "count", waited[i])
		}
	}
}

// count is "1 thing" or "2 things".
func count(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}
