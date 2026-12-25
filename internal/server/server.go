// Package server is the Upkeep server as far as it is built: it knows its list of agents, and passes lease messages from
// one to another (decision 39). It can neither make nor read one: each is sealed by its sender, and checked by its
// receiver (decision 38). So a hijacked server can delay, drop or repeat them, which the protocol allows for (decision
// 31), and no more.
package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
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
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/journal"
	"github.com/kabsdk/upkeep/internal/promtext"
	"github.com/kabsdk/upkeep/internal/sealed"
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
	perName     = 4               // connections under one name
	idle        = 5 * time.Minute // a connection without a stream is closed after this
	refusals    = 10              // refused connections that are logged each minute; the rest are counted
	perMinute   = 10              // lines a minute of one kind that one agent, token or person can cause; the rest are counted
)

// Server passes lease messages on between the agents in its list.
type Server struct {
	upkeepv1.UnimplementedUpkeepServer
	cfg    *Config
	files  agentconfig.Files
	log    *slog.Logger
	now    func() time.Time
	agents map[string]bool
	cert   tls.Certificate
	// Every so often the server reads the CA and the CRL again if they changed, looks at each stream's certificate, and
	// says what it dropped.
	every     time.Duration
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

	mu      sync.Mutex
	ca      *identity.CA
	seen    *identity.CA         // with the newest CRL of each CA since the start, also of one that went: only to compare with
	started time.Time            // when New made it
	gone    map[string]time.Time // when each agent's stream ended, since the server started
	came    map[string]time.Time // when each agent first connected, since the server started
	boots   map[string]string    // the boot that each agent was in, as its last Hello said
	held    map[string]Held      // the agents that are paused or quarantined; nil until the store has been read
	holding sync.Mutex           // held while one of them changes
	noted   map[string]noted     // how many entries each agent's connection has in the feed, lately
	asides  map[string]noted     // how many runs of each agent it put aside, lately (see putAside)
	days    map[string]*day      // what it kept of each agent's runs, lately (see keep)
	unsaved map[string]bool      // the agents whose quarantine isn't written down yet
	stamps  [2]stamp             // of the CA and the CRL, when they were read
	people  *peopleCert          // the people port's own certificate, if people.tls names one
	// The stamps of people.tls's files when they had a certificate that wasn't good yet, which is said once.
	peopleSoon [2]stamp
	sessions   map[string]*session
	lost       map[string]unanswered   // by agent
	asked      map[string]asked        // by agent
	names      map[string]*name        // what the server knows of each name that has connected
	configs    map[string]*AgentConfig // what each agent last said of its config
	statuses   map[string]*agentStatus // what each agent last said of its state, since the server started
	said       map[string]string       // why the server has nothing of an agent's config, when it knows
	marks      map[string]bool         // whether the agent marks the runs of upkeep unblock (decision 44)
	refused    journal.Few             // connections on the agents' port
	strangers  journal.Few             // what the people port says of somebody who has shown nothing
	callers    map[string]*callerLines // what it says it refused each token and person, by caller.key
	changes    map[string]*allowance   // what each of them may still ask for: see mayAsk
	waited     [2]int                  // connections that waited for a place, on each port
	agentsMost int                     // the places on the agents' port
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

// name is what the server keeps of an agent across its connections and streams.
type name struct {
	conns   int
	tokens  float64
	filled  time.Time
	dropped int
	last    string // why the last one was dropped
	// How often the agent was refused since that was logged, and when it was.
	refused   int
	refusedAt time.Time
	said      [2]journal.Few // the lines about it that it can cause without end, by their kind
}

// The kinds of lines about an agent that agentSays counts. Two, so that a connection that comes and goes doesn't hide that the
// agent's messages can't be stored.
const (
	aboutMessages = iota // its runs' messages couldn't be stored, or came after a gap
	aboutStream          // it connected, its stream ended, and what the server can't use of its Hello and its state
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
	cert   *x509.Certificate
	from   string // the address it connected from
	since  time.Time
	out    chan *upkeepv1.ServerMsg
	ctx    context.Context
	end    context.CancelCauseFunc
	warned bool // whether the server warned of a state of the agent's that it couldn't use; under Server.mu
}

// files are those that the server reads, as it has them after load.
type files struct {
	ca      *identity.CA
	stamps  [2]stamp
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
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
// other. Whether the certificate is good now is peopleDates': only browsers use it, so one that has expired doesn't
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
		return nil, "cert", fmt.Errorf("it and %s aren't a certificate and its key, in PEM: %w", t.Key, err)
	}
	return &peopleCert{cert: pair, stamps: stamps}, "", nil
}

// peopleDates says why the people port's certificate isn't good now, if it isn't.
func peopleDates(leaf *x509.Certificate, now time.Time) error {
	switch {
	case now.Before(leaf.NotBefore):
		return fmt.Errorf("it is good only from %s", leaf.NotBefore.UTC().Format(time.DateTime+" MST"))
	case !now.Before(leaf.NotAfter):
		return fmt.Errorf("it expired on %s", leaf.NotAfter.UTC().Format(time.DateTime+" MST"))
	}
	return nil
}

// load reads the server's files, as f checks them: the CA, the CRL, the server's certificate and its key, and the
// sign-in's client secret. Each problem is said at its key in the config. missing are those of them that aren't there.
func load(cfg *Config, f agentconfig.Files, now time.Time) (l files, problems, missing []string) {
	problem := func(key, path string, err error) {
		if !strings.Contains(key, ".") {
			key = "tls." + key
		}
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
	var err error
	if l.ca, l.stamps, err = readCA(cfg, f); err != nil {
		key, path := "ca", cfg.TLS.CA
		if errors.As(err, new(*crlError)) {
			key, path = "crl", cfg.TLS.CRL
		}
		problem(key, path, err)
	}
	if data, err := f.ReadFile(cfg.TLS.Cert); err != nil {
		problem("cert", cfg.TLS.Cert, err)
	} else if l.cert, err = identity.ReadCertificate(data); err != nil {
		problem("cert", cfg.TLS.Cert, err)
	} else if l.ca != nil {
		if err := l.ca.Check(l.cert, cfg.Name, identity.Server, now); err != nil {
			problem("cert", cfg.TLS.Cert, fmt.Errorf("it isn't the Upkeep server's certificate for %s: %w", cfg.Name, err))
		}
	}
	if data, err := f.ReadKey(cfg.TLS.Key); err != nil {
		problem("key", cfg.TLS.Key, err)
	} else if l.key, err = identity.Key(data); err != nil {
		problem("key", cfg.TLS.Key, err)
	} else if l.cert != nil && !l.key.PublicKey.Equal(l.cert.PublicKey) {
		problem("cert", cfg.TLS.Cert, fmt.Errorf("it is for another key than the one in %s", cfg.TLS.Key))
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
				problem(key, path, errors.New("it isn't the client's secret on one line"))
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

// crlError is a CRL that can't be used.
type crlError struct{ error }

func (e *crlError) Unwrap() error { return e.error }

// readCA reads the CA's certificates and the CRL. A CRL that the CA didn't sign, or none, and the server takes nobody.
func readCA(cfg *Config, f agentconfig.Files) (*identity.CA, [2]stamp, error) {
	var stamps [2]stamp
	for i, path := range []string{cfg.TLS.CA, cfg.TLS.CRL} {
		if fi, err := os.Stat(path); err == nil {
			stamps[i] = stamp{fi.ModTime(), fi.Size()}
		}
	}
	data, err := f.ReadFile(cfg.TLS.CA)
	if err != nil {
		return nil, stamps, err
	}
	ca, err := identity.ReadCA(data)
	if err != nil {
		return nil, stamps, err
	}
	if data, err = f.ReadFile(cfg.TLS.CRL); err == nil {
		err = ca.ReadCRL(data)
	}
	if err != nil {
		return nil, stamps, &crlError{err}
	}
	return ca, stamps, nil
}

// New reads the server's certificate and key, the CA and the CRL, as f checks them. Without any of them it can't serve.
func New(cfg *Config, f agentconfig.Files, log *slog.Logger) (*Server, error) {
	now := f.Now
	if now == nil {
		now = time.Now
	}
	l, problems, missing := load(cfg, f, now())
	if all := append(missing, problems...); len(all) > 0 {
		return nil, errors.New(strings.Join(all, "\n"))
	}
	s := &Server{cfg: cfg, files: f, log: log, now: now, agents: map[string]bool{}, every: 30 * time.Second, hello: helloWithin,
		store: NewMemoryStore(), loc: time.Local, zone: zone.Name(), configs: map[string]*AgentConfig{}, said: map[string]string{},
		marks: map[string]bool{}, metricsPoke: make(chan struct{}, 1), started: now(), gone: map[string]time.Time{}, noted: map[string]noted{}, asides: map[string]noted{},
		came: map[string]time.Time{}, boots: map[string]string{}, finding: make(chan struct{}, finders), trying: make(chan struct{}, finders), ahead: make(chan struct{}, finders), peopleMost: peoplePlaces,
		ca: l.ca, seen: l.ca, stamps: l.stamps, sessions: map[string]*session{}, statuses: map[string]*agentStatus{}, names: map[string]*name{}, lost: map[string]unanswered{}, asked: map[string]asked{},
		cert: tls.Certificate{Certificate: [][]byte{l.cert.Raw}, PrivateKey: l.key, Leaf: l.cert}, people: l.people}
	for _, a := range cfg.Agents {
		s.agents[a] = true
	}
	s.agentsMost = max(64, perName*len(s.agents))
	if cfg.People != nil && cfg.People.SignIn != nil {
		s.in = newSignIn(cfg.People.SignIn, l.secret, l.secret2, log, now)
		s.in.few = s.strangerSays
		s.in.tokens, s.in.names = map[string]bool{}, s.store
		for _, t := range cfg.People.Tokens {
			s.in.tokens[alike(t.Name)] = true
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
	s.sched.says = func(agent string) bool { return s.agentSays(agent, aboutMessages) }
	return s, nil
}

func (s *Server) currentCA() *identity.CA {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ca
}

// good says why an agent's certificate isn't good for the connection now, or nil if it is.
func (s *Server) good(c *x509.Certificate, name string) error {
	ca := s.currentCA()
	if err := ca.Check(c, name, identity.Connection, s.now()); err != nil {
		return err
	}
	return ca.SaysWhatItRevoked(c)
}

// admit says why the certificate of a connection isn't an agent's, or nil if it is. Whether the agent is in the list is
// looked at on the stream, where the agent can be told.
func (s *Server) admit(chain []*x509.Certificate) error {
	if len(chain) == 0 {
		return errors.New("no certificate")
	}
	c := chain[0]
	if len(c.DNSNames) != 1 {
		return fmt.Errorf("a certificate for %d names, and not for one", len(c.DNSNames))
	}
	if err := s.good(c, c.DNSNames[0]); err != nil {
		return fmt.Errorf("the certificate of %s: %w", short(c.DNSNames[0]), err)
	}
	return nil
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

// refuseAgent logs that an agent with a good certificate was refused: once a minute for each, so that neither it nor a
// stranger's connections hide another's.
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

// enter counts a connection under a name, unless that name has as many as it may.
func (s *Server) enter(who string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nameOf(who)
	if n.conns >= perName {
		return false
	}
	n.conns++
	return true
}

func (s *Server) leave(who string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.nameOf(who)
	n.conns--
	if n.conns == 0 && !s.agents[who] {
		delete(s.names, who)
	}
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

// counting counts each connection under the name in its certificate, and refuses more than perName.
type counting struct {
	credentials.TransportCredentials
	s *Server
}

func (c counting) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, info, err := c.TransportCredentials.ServerHandshake(raw)
	if err != nil {
		return nil, nil, err
	}
	who := info.(credentials.TLSInfo).State.PeerCertificates[0].DNSNames[0] // as admit took it
	if !c.s.enter(who) {
		conn.Close()
		err := fmt.Errorf("%s has %d connections already", short(who), perName)
		c.s.refuse(raw.RemoteAddr().String(), err)
		return nil, nil, err
	}
	if p, ok := raw.(*placed); ok { // it has shown who it is, and keeps its place
		p.shown(who) // enter says how many it may have
	}
	return &counted{Conn: conn, leave: sync.OnceFunc(func() { c.s.leave(who) })}, info, nil
}

func (c counting) Clone() credentials.TransportCredentials {
	return counting{c.TransportCredentials.Clone(), c.s}
}

type counted struct {
	net.Conn
	leave func()
}

func (c *counted) Close() error {
	c.leave()
	return c.Conn.Close()
}

// Serve takes agents on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	base := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{s.cert},
		ClientAuth:   tls.RequestClientCert, // checked by admit, against Upkeep's CA alone; no certificate there too
	}
	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			from := hello.Conn.RemoteAddr().String()
			c := base.Clone()
			c.VerifyConnection = func(cs tls.ConnectionState) error {
				err := s.admit(cs.PeerCertificates)
				if err != nil {
					s.refuse(from, err)
				}
				return err
			}
			return c, nil
		},
	}
	g := grpc.NewServer(grpc.Creds(counting{credentials.NewTLS(cfg), s}), grpc.MaxRecvMsgSize(maxMessage),
		grpc.MaxHeaderListSize(maxHeaders), grpc.MaxConcurrentStreams(2), grpc.ConnectionTimeout(10*time.Second),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: time.Minute, Timeout: 20 * time.Second, MaxConnectionIdle: idle}))
	upkeepv1.RegisterUpkeepServer(g, s)
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	// A restore isn't in the unit's journal, which is the audit log. It left the feed's newest entry, and the first start after it says
	// that in the log.
	if last, err := s.store.LastEntry(); err == nil && last.By == RestoredBy && last.Text == putBack {
		s.log.Warn(fmt.Sprintf("the first start since %s %s, on %s: %s", RestoredBy, putBack,
			time.UnixMilli(last.At).In(s.loc).Format("2006-01-02 15:04"), last.Reason), "by", RestoredBy)
	}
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
		s.stopping.Store(true) // the streams that end now aren't news
		g.Stop()
	}()
	err := g.Serve(newPlaces(l, s.agentsMost, func(from string) { s.refuse(from, errPlace) }, func() { s.waits(agentsPort) }))
	if ctx.Err() != nil {
		s.log.Info("the Upkeep server stops")
		return nil
	}
	return err
}

// Session is one agent's stream: a Hello, then lease messages both ways until either side ends it.
func (s *Server) Session(stream upkeepv1.Upkeep_SessionServer) (err error) {
	ctx := stream.Context()
	cert, from, err := peerOf(ctx)
	if err != nil {
		return status.Error(codes.Unauthenticated, err.Error())
	}
	name := cert.DNSNames[0]
	if !s.agents[name] {
		s.refuseAgent(short(name), from, "isn't in the list of agents")
		return status.Errorf(codes.PermissionDenied, "%s isn't in the Upkeep server's list of agents", short(name))
	}
	if err := s.admits(name); err != nil {
		s.refuseAgent(name, from, "is quarantined")
		return err
	}
	// Again: the connection may be older than the CRL, or the certificate's end.
	if err := s.good(cert, name); err != nil {
		if s.agentSays(name, aboutStream) {
			s.log.Warn(fmt.Sprintf("%s's certificate isn't good any more; refused", name), "agent", name, "from", from, "error", err)
		}
		return status.Errorf(codes.Unauthenticated, "the certificate of %s isn't good any more: %v", name, err)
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
	if err := s.admits(name); err != nil { // it may have been quarantined since its stream began
		return err
	}
	if err := stream.Send(&upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Welcome{Welcome: &upkeepv1.Welcome{Version: version.Version, TakesStatus: true}}}); err != nil {
		return err
	}
	sess := s.open(ctx, name, cert, from, hello)
	if sess == nil {
		return s.admits(name)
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
				return status.Error(codes.InvalidArgument, "a message of a kind that the server doesn't take")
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

// startSchedules reads what the agents last said of their configs, and starts the schedules (decision 44).
func (s *Server) startSchedules(ctx context.Context) error {
	configs, err := s.store.Configs()
	if err != nil {
		return fmt.Errorf("can't read what the agents said of their configs: %w", err)
	}
	held, err := s.store.Held()
	if err != nil {
		return fmt.Errorf("can't read which agents are paused or quarantined: %w. If the database is broken, put a copy back: sudo upkeep-server restore FILE", err)
	}
	s.mu.Lock()
	s.held = held
	for a, c := range configs {
		if _, heard := s.configs[a]; s.agents[a] && !heard {
			s.configs[a] = c
		}
	}
	s.mu.Unlock()
	return s.sched.start(ctx)
}

// send sends what comes for an agent, until its stream ends. An agent that doesn't read holds up only this.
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

func peerOf(ctx context.Context) (*x509.Certificate, string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return nil, "", errors.New("no peer")
	}
	info, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(info.State.PeerCertificates) == 0 || len(info.State.PeerCertificates[0].DNSNames) != 1 {
		return nil, "", errors.New("no certificate")
	}
	return info.State.PeerCertificates[0], p.Addr.String(), nil
}

// asText is what somebody else said, with a ? for what isn't shown as itself, such as a control character.
func asText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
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

// open takes an agent's stream, or gives nil if the agent has been quarantined since it was let in. An older one under the
// same name ends: it may be what a cut network left behind.
func (s *Server) open(ctx context.Context, name string, cert *x509.Certificate, from string, hello *upkeepv1.Hello) *session {
	ctx, end := context.WithCancelCause(ctx)
	sess := &session{name: name, bootID: hello.GetBootId(), cert: cert, from: from, since: s.now(), out: make(chan *upkeepv1.ServerMsg, queue),
		ctx: ctx, end: end}
	sess.asking.last, sess.asking.answers = hello.GetLastSeq(), make(chan *upkeepv1.Answer, 1)
	s.mu.Lock()
	if s.held[name].Quarantined != nil {
		s.mu.Unlock()
		end(nil)
		return nil
	}
	old := s.sessions[name]
	s.sessions[name] = sess
	delete(s.statuses, name) // it says its state again on this stream
	s.mu.Unlock()
	if old != nil {
		old.end(fmt.Errorf("a newer stream of %s, from %s, took its place", name, from))
		if s.agentSays(name, aboutStream) {
			s.log.Warn(fmt.Sprintf("a newer stream of %s, from %s, took the place of the one from %s", name, from, old.from), "agent", name)
		}
	}
	return sess
}

func (s *Server) close(sess *session, err error) {
	s.mu.Lock()
	latest := s.sessions[sess.name] == sess
	if latest {
		delete(s.sessions, sess.name)
		s.gone[sess.name] = s.now()
	}
	st := s.statuses[sess.name]
	s.mu.Unlock()
	cause := context.Cause(sess.ctx) // before it is ended here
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
	case s.stopping.Load(), !latest: // the server stops; or a newer stream took its place, and connected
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
		return t.UnixMilli()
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
// asks again (decision 31), and a message that was kept would only be older. One for an agent that isn't connected is
// dropped without a word, as that is how it is while a member reboots.
func (s *Server) relay(from *session, m *upkeepv1.LeaseMsg) {
	now := s.now()
	why := ""
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.held[from.name].Quarantined != nil {
		return
	}
	n := s.nameOf(from.name)
	switch {
	case !n.take(now):
		why = fmt.Sprintf("it sends more than %d a second", perSecond)
	case sealed.Message{Body: m.Body, Cert: m.Cert, Sig: m.Sig}.TooLong():
		why = "it is too long"
	case m.To == from.name:
		why = "it is for its sender"
	case !s.agents[m.To]:
		why = fmt.Sprintf("it is for %q, which isn't in the list of agents", short(m.To))
	default:
		to := s.sessions[m.To]
		if to == nil {
			return
		}
		select {
		// Only what the server knows, which TooLong has measured: a field that a newer agent adds comes with a newer server.
		case to.out <- &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Lease{Lease: &upkeepv1.LeaseMsg{To: m.To, Body: m.Body, Cert: m.Cert, Sig: m.Sig}}}:
			return
		default:
			why = fmt.Sprintf("%s doesn't take its messages fast enough", m.To)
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

// watch reads the CA and the CRL again when they change, ends the stream of an agent whose certificate isn't good any
// more, and says what was dropped.
func (s *Server) watch(ctx context.Context) {
	t := time.NewTicker(s.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.look()
			s.saveHeld()
			s.report()
		}
	}
}

func (s *Server) look() {
	s.mu.Lock()
	old, seen := s.stamps, s.seen
	s.mu.Unlock()
	var now [2]stamp
	for i, path := range []string{s.cfg.TLS.CA, s.cfg.TLS.CRL} {
		if fi, err := os.Stat(path); err == nil {
			now[i] = stamp{fi.ModTime(), fi.Size()}
		}
	}
	if now != old {
		ca, stamps, err := readCA(s.cfg, s.files)
		if err == nil {
			if err = ca.TakesBack(seen); err != nil {
				err = fmt.Errorf("%w, so agents that were revoked would be let in again. Take the one that is up to date from the CA's "+
					"folder; if this is meant, restart the server", err)
			}
		}
		s.mu.Lock()
		if err != nil {
			s.stamps = now // said once, until it changes again
			s.mu.Unlock()
			s.log.Error("the CA or the CRL changed, and can't be used; the server goes on with the ones it had", "error", err)
		} else {
			s.ca, s.seen, s.stamps = ca, ca.Newest(seen), stamps
			s.mu.Unlock()
			s.log.Info(fmt.Sprintf("read the CA and the CRL again; they revoke %s", count(ca.Revoked(), "certificate")), "revoked", ca.Revoked())
		}
	}
	s.lookPeople()
	s.mu.Lock()
	all := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	s.mu.Unlock()
	for _, sess := range all {
		if err := s.good(sess.cert, sess.name); err != nil {
			sess.end(fmt.Errorf("the certificate of %s isn't good any more: %w", sess.name, err))
			s.log.Warn(fmt.Sprintf("ended the stream of %s, as its certificate isn't good any more", sess.name), "agent", sess.name, "error", err)
		}
	}
}

// lookPeople reads the people port's certificate again if its files changed, such as when it was renewed. One that
// can't be used is said once, and the port goes on with the one it had.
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
	p, which, err := readPeopleCert(t, s.files, s.now())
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
		s.log.Error("people.tls changed, and can't be used; the people port goes on with the certificate it had",
			"key", "people.tls."+which, "error", err)
		return
	}
	s.mu.Lock()
	s.people = p
	s.mu.Unlock()
	s.log.Info(fmt.Sprintf("read the people port's certificate again; it is good until %s", p.cert.Leaf.NotAfter.UTC().Format(time.DateTime+" MST")))
	s.metricsChanged()
}

// peopleCertificate is the certificate that the people port shows: its own, or the server's.
func (s *Server) peopleCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.people != nil {
		return &s.people.cert, nil
	}
	return &s.cert, nil
}

// report says what was dropped since the last time, and how many lines didn't go into the log, by who caused them.
func (s *Server) report() {
	type drop struct {
		who, last string
		count     int
	}
	var drops []drop
	type line struct{ text, key, who string }
	var more []line
	s.mu.Lock()
	for who, n := range s.names {
		if n.dropped > 0 {
			drops = append(drops, drop{who, n.last, n.dropped})
			n.dropped = 0
		}
		for kind, about := range []string{"its runs' messages", "its connection"} {
			if u := n.said[kind].Unsaid(); u > 0 {
				more = append(more, line{fmt.Sprintf("%s: %s about %s, which aren't in the log one by one", who, count(u, "more line"), about), "agent", who})
			}
		}
	}
	for key, c := range s.callers {
		if u := c.Unsaid(); u > 0 {
			more = append(more, line{fmt.Sprintf("%s refused %s %s, which aren't in the log one by one", c.who.at(), c.who.name, count(u, "more request")),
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
	unsaid := s.refused.Unsaid()
	strangers, waited := s.strangers.Unsaid(), s.waited
	s.waited = [2]int{}
	s.mu.Unlock()
	for _, d := range drops {
		s.log.Warn(fmt.Sprintf("dropped %s from %s; the last because %s", count(d.count, "lease message"), d.who, d.last),
			"agent", d.who, "count", d.count, "last", d.last)
	}
	slices.SortFunc(more, func(a, b line) int { return strings.Compare(a.text, b.text) })
	for _, m := range more {
		s.log.Warn(m.text, m.key, m.who)
	}
	if unsaid > 0 {
		s.log.Warn(fmt.Sprintf("refused %s, which aren't in the log one by one", count(unsaid, "more connection")), "count", unsaid)
	}
	if strangers > 0 {
		s.log.Warn(fmt.Sprintf("the people port refused somebody who has shown no token and no session %s, which aren't in the log one by one",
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
