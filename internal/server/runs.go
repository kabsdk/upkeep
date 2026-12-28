package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"github.com/kabsdk/upkeep/internal/link"
)

// Store keeps the runs' messages that the agents send.
type Store interface {
	// Add stores an agent's run's messages, numbered from first, and says up to which number it has all of them. One that
	// says nothing only counts. config is the hash of the config that the run began with, or empty. It is noted with messages of a run that goes on, and once:
	// an agent that somebody broke into could say it of an old run that has none.
	Add(agent, run string, first uint64, msgs []*upkeepv1.RunMsg, config string) (upto uint64, err error)
	// Born notes when an agent's run began, by the agent's clock, and that the server hears it now. A run of its name that
	// began at another time is another one: Born gives that one a name of its own, and returns it. If it is not sure that the
	// run began then, as by an answer, one that began later is this one. If another would have to get a name and may is
	// false, nothing changes, and the error is errAsides.
	Born(agent, run string, at, now int64, sure, may bool) (old string, err error)
	// Restored gives a run another name, which it returns, if these messages are not the ones that the store has of it. If it
	// may not, nothing changes, and the error is errAsides. What names the run before now goes with the one that gets another name.
	Restored(agent, run string, first uint64, msgs []*upkeepv1.RunMsg, now int64, may bool) (old string, err error)
	// Follow is a schedule's turn with the name that its run has now, and the run's result, "" until it has ended, also while the
	// store has only an older run of that name.
	Follow(t Turn) (now Turn, result string, err error)
	// BornAt is when a run began, by the agent's clock, or 0 if the store does not know.
	BornAt(agent, run string) (int64, error)
	// Old are at most limit runs, each an agent and its run, that the server first heard of before a time and that may go.
	Old(before int64, limit int) ([][2]string, error)
	// Forget deletes those of these runs that are still that old.
	Forget(before int64, runs [][2]string) error
	// Unended are the latest runs of an agent that the store has no end of, at most limit, with how many messages it has of each.
	Unended(agent string, limit int) (map[string]uint64, error)
	// Run is what the store knows of a run, and whether it has it.
	Run(agent, run string) (RunInfo, bool, error)
	// Messages are at most limit of a run's messages, from number from on.
	Messages(agent, run string, from uint64, limit int) ([]Numbered, error)
	// Runs are the runs of a query, the latest first, each with its agent.
	Runs(ctx context.Context, q RunQuery) ([]RunInfo, error)
	// JobRuns are the latest runs of an agent's job, or of each of its jobs if job is "", at most each of a job, the latest
	// first.
	JobRuns(ctx context.Context, agent, job string, each int) ([]RunInfo, error)
	// LastRuns are the latest run of each of an agent's jobs that ended with one of results, or that ended at all if none
	// are given, in no order.
	LastRuns(agent string, results ...string) ([]RunInfo, error)
	// LastChange is the latest run of one of these jobs of an agent that may have changed the machine, and the latest since that passed and
	// had nothing to change: each nil if there is none. A run of version 0.1.0 that only unblocked the agent is neither.
	LastChange(agent string, jobs []string) (change, idle *RunInfo, err error)
	// Newest is the latest run of an agent's job that ended with one of results, or at all if none are given; nil if there is none. Not one of
	// version 0.1.0 that only unblocked the agent: that says nothing of what the job does.
	Newest(agent, job string, results ...string) (*RunInfo, error)
	// Detail fills in who asked for each of the runs, how it ended, its steps and its lease. Each has its agent.
	Detail(runs []RunInfo) error
	// Asked notes that the server asked for an agent's run, for whoever by names, and when the run began by the agent's clock. Not for one that
	// the server had heard of before since, when it asked. Detail goes by it.
	Asked(agent, run, by string, at, since int64) error
	// Person says whether a name in the record is this person's, by the provider's ID of them, or nobody's yet. With take it is theirs
	// from then on.
	Person(name, sub string, take bool) (mine bool, err error)
	// LastOut is when a run of an agent's last ended a lease of its group, or 0.
	LastOut(agent string) (int64, error)
	// Facts are a run's facts, by their keys.
	Facts(agent, run string) ([]RunFact, error)
	// LatestFacts are the latest values of the facts of each of an agent's jobs, or of every agent's if agent is "", by their
	// jobs and keys.
	LatestFacts(agent string) (map[string][]AgentFact, error)
	// FactRuns are the runs of an agent's job that reported a fact and stand after a place, the latest first, at most limit.
	FactRuns(ctx context.Context, agent, job, key string, after place, limit int) ([]FactRun, error)
	// FindOutput finds the latest runs whose output has text in it, at most foundOfOne of an agent and limit in all, until
	// ctx ends.
	FindOutput(ctx context.Context, text string, limit int) (Search, error)

	// LoadSchedules reads the latest document of schedules, each schedule's state, and the runs that had not ended.
	LoadSchedules() (Document, map[string]*schedState, []*SchedRun, error)
	// SaveDocument keeps a new revision of the schedules, the change that made it, and what that did to the schedules' states: all or nothing.
	SaveDocument(d Document, c Change, states map[string]*schedState) error
	// Changes are the changes of the schedules that stand after a place, the latest first, at most limit.
	Changes(ctx context.Context, after place, limit int) ([]Change, error)
	// SaveState keeps a schedule's pause, block and run count.
	SaveState(name string, s *schedState) error
	// SaveRun keeps a schedule's run as it is now.
	SaveRun(r *SchedRun) error
	// BeginRun keeps a schedule's new run and the state that counts it: both, or neither.
	BeginRun(s *schedState, r *SchedRun) error
	// SchedRuns are a schedule's runs before one of them, or all if before is 0, the latest first, at most limit.
	SchedRuns(name string, before int64, limit int) ([]*SchedRun, error)
	// SchedRun is one of a schedule's runs, or nil.
	SchedRun(name string, n int64) (*SchedRun, error)
	// LastSchedRun is the latest of a schedule's runs that has ended, or nil.
	LastSchedRun(name string) (*SchedRun, error)
	// SaveConfig keeps what an agent last said of its config; nil forgets it.
	SaveConfig(agent string, c *AgentConfig) error
	// Configs are what each agent last said of its config.
	Configs() (map[string]*AgentConfig, error)
	// SaveVersion keeps the config that an agent has now, by its hash, for the runs that begin with it: file is empty if the agent did not send
	// it, and hash if the agent does not say that. The store keeps keptConfigs of an agent: those without a run go first, and dropped says that one
	// with a run went.
	SaveVersion(agent, hash, file string, now int64) (dropped bool, err error)
	// VersionOf is the hash of the config that a run began with, or empty.
	VersionOf(agent, run string) (string, error)
	// Version is a version of an agent's config.
	Version(agent, hash string) (file string, found bool, err error)
	// PassedBefore is the last run of a run's job before it that passed, or empty. Not one of version 0.1.0 that only unblocked the agent, nor
	// one that came later than sentTogether after it.
	PassedBefore(agent, run string) (string, error)
	// ForgetVersions deletes the versions that no run has and that were replaced before a time.
	ForgetVersions(before int64) error
	// SaveHeld keeps what a person decided about an agent: that it is paused, or quarantined.
	// pairs are all the keys that it has had, if they change with that.
	SaveHeld(agent string, h Held, pairs ...Pair) error
	// SaveKeys keeps what a change of the list of machines brings, and Pairs are the keys that every agent has had in it.
	SaveKeys(n KeyNotes) error
	Pairs() (map[string][]Pair, error)
	// Held is what holds each agent back that something does.
	Held() (map[string]Held, error)

	// SaveEntry keeps an entry of the page's activity feed.
	SaveEntry(e Entry) error
	// Entries are the entries of a query, the latest first.
	Entries(ctx context.Context, q EntryQuery) ([]Entry, error)
	// TurnOf is the schedule's run of which an agent's run was a turn, once that has ended, or nil.
	TurnOf(agent, run string) (*TurnOf, error)
	// LastEntry is the one that was kept last, whatever the clock said then, or an empty one.
	LastEntry() (Entry, error)
	// Dropped says of which of these kinds the store has dropped entries, as they were too many: of one agent, or of any if it is empty.
	Dropped(agent string, kinds []string) ([]Dropped, error)
	// ForgetEntries deletes the entries from before a time.
	ForgetEntries(before int64) error
}

// Numbered is one of a run's messages, and its number in the run.
type Numbered struct {
	N   uint64
	Msg *upkeepv1.RunMsg
}

// maxRunMsgs is the most messages of one run that the server keeps. Of those after it, it keeps only the run's end. A
// variable for tests.
var maxRunMsgs uint64 = 1 << 20

// runName is a run's name, such as patch-15: a job's name, as an agent's config has them, and a number.
var runName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}-[1-9][0-9]{0,18}$`)

// keptName is a run's name as the server may have it: also patch-15.1, an older run whose name another took (see aside).
var keptName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}-[1-9][0-9]{0,18}(\.[1-9][0-9]{0,8})?$`)

// runNumber is the part of such a name after the job's.
var runNumber = regexp.MustCompile(`^[1-9][0-9]{0,18}(\.[1-9][0-9]{0,8})?$`)

// RunInfo is what the store knows of a run.
type RunInfo struct {
	Agent   string `json:"agent,omitempty"` // where one list has the runs of more agents than one
	Run     string `json:"run"`
	Job     string `json:"job,omitempty"`   // as the API gives it
	Started int64  `json:"started"`         // Unix milliseconds of its first message
	Ended   int64  `json:"ended,omitempty"` // of its last, once it has ended
	Result  string `json:"result,omitempty"`
	// What Detail fills in: who asked for it, how it ended in the agent's words, and the steps that it came to.
	By    string    `json:"by,omitempty"`
	Text  string    `json:"text,omitempty"`
	Steps []StepRun `json:"steps,omitempty"`
	// What its scripts say of it, in the fact of that name.
	Summary string `json:"summary,omitempty"`
	// When it got its group's lease, and when it ended the lease, in Unix milliseconds, as the agent said it. A run that
	// blocked its agent has no end, and the one that went on with it has only that.
	LeaseTaken int64 `json:"lease_taken,omitempty"`
	LeaseOver  int64 `json:"lease_over,omitempty"`

	n         uint64 // how many messages of it the store has, as Run gives it
	unchanged bool   // its agent said with its end that it did not change the machine (saysUnchanged), as Run gives it too
	// For the store in memory: it only unblocked an agent of version 0.1.0, and it may have changed the machine.
	unblocks, changed bool
	under             bool // it passed in a schedule's run which has ended
}

// UseStore makes the server keep the runs' messages in st, which it does in memory if this is not called before Serve.
func (s *Server) UseStore(st Store) {
	s.store = st
	s.sched.st = st
	if s.in != nil {
		s.in.names = st
	}
}

// answerWithin is how long Ask waits for an agent's answer, askAgainAfter when it sends the request once more meanwhile, and askAgainWithin how long the server asks with the same
// number again, for the same job, when it did not get the answer: the agent then gives the same answer.
const (
	answerWithin   = 30 * time.Second
	askAgainAfter  = 10 * time.Second
	askAgainWithin = 10 * time.Minute
)

// unanswered is a request whose answer the server did not get.
type unanswered struct {
	seq uint64
	job string
	at  time.Time
}

// asked is the last request that an agent got, and for whom: more than one if its answer was lost and somebody else asked again.
type asked struct {
	job   string
	by    []string
	since int64  // when, in Unix milliseconds; the first time, if it was asked again
	run   string // which it became, once the server knows
	at    int64  // when that began, by the agent's clock
}

// noteAsked keeps for whom the server asked for a run of an agent, which began at at by the agent's clock, if it is the one that its last
// request became: by the answer, or by the run's first message, which may come before the answer or without it.
func (s *Server) noteAsked(agent, run, says string, at int64) {
	s.mu.Lock()
	q := s.asked[agent]
	by, through := strings.CutPrefix(says, throughServer)
	mine := q.job != "" && q.job == jobOf(run) && (says == "" || (q.run == "" || q.run == run && q.at == at) && through && slices.Contains(q.by, by))
	if mine {
		q.run, q.at = run, at
		s.asked[agent] = q
	}
	s.mu.Unlock()
	if !mine {
		return
	}
	for _, by := range q.by {
		if err := s.store.Asked(agent, run, by, at, q.since); err != nil {
			s.log.Warn(fmt.Sprintf("cannot note that %s's %s was for %s, so the web interface says that the agent says so", agent, run, by), "agent", agent,
				"run", run, "by", by, "error", err)
		}
	}
}

// ErrNotConnected is an agent that has no stream to the server now.
var ErrNotConnected = errors.New("the agent is not connected to the Upkeep server")

// errBusy is an agent whose stream is full, so that the request was not sent.
var errBusy = errors.New("does not take its messages fast enough")

// Refused is a request or an abort that the agent refused, and why.
type Refused struct{ Why string }

func (r Refused) Error() string { return "the agent refused: " + r.Why }

// asking is what a session keeps of the job requests: one at a time.
type asking struct {
	turn    chan struct{} // has one while a request is asked
	last    uint64        // the agent's last request number, as the server knows it
	answers chan *upkeepv1.Answer
}

func newAsking(last uint64) asking {
	return asking{turn: make(chan struct{}, 1), last: last, answers: make(chan *upkeepv1.Answer, 1)}
}

// Ask asks an agent to run a job, for whoever by names and why, and says which run it became, such as patch-15. The
// agent decides whether it may run, and the request has nothing but the job's name.
func (s *Server) Ask(ctx context.Context, agent, job, by, reason string) (string, error) {
	run, _, err := s.ask(ctx, agent, job, by, reason, func() error { return nil })
	return run, err
}

func (s *Server) ask(ctx context.Context, agent, job, by, reason string, may func() error) (run string, born int64, err error) {
	q := link.Msg{Request: &link.Request{Seq: 1, Job: job, By: by, Reason: reason}}
	if err := q.Check(); err != nil {
		return "", 0, err
	}
	sess := s.session(agent)
	if sess == nil {
		return "", 0, ErrNotConnected
	}
	select {
	case sess.asking.turn <- struct{}{}:
		defer func() { <-sess.asking.turn }()
	case <-ctx.Done(): // the caller gave up while another request was asked
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if sess.ctx.Err() != nil { // it is ending, as at a quarantine: nothing sent now reaches the agent
		return "", 0, ErrNotConnected
	}
	if err := may(); err != nil {
		return "", 0, err
	}
	again := s.unanswered(agent, job, sess.asking.last)
	s.mu.Lock()
	whom := asked{job: job, by: []string{by}, since: s.now().UnixMilli()}
	if was := s.asked[agent]; again && was.job == job {
		whom.by, whom.since, whom.run, whom.at = append(whom.by, was.by...), was.since, was.run, was.at
	}
	s.asked[agent] = whom
	s.mu.Unlock()
	for try := 0; ; try++ {
		seq := sess.asking.last + 1
		if again {
			seq, again = sess.asking.last, false
		}
		m := &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Request{Request: &upkeepv1.JobRequest{Seq: seq, Job: job, BootId: sess.bootID,
			RequestedBy: by, Reason: reason}}}
		select {
		case <-sess.asking.answers: // to a request before this one, which was sent twice
		default:
		}
		select {
		case sess.out <- m:
		default:
			return "", 0, fmt.Errorf("%s %w", agent, errBusy)
		}
		// Whatever comes now, this number may be taken: if it was, the next one is the one after it, and if it was not,
		// the agent says so and the server catches up.
		sess.asking.last = max(sess.asking.last, seq)
		a, err := sess.answer(ctx, m)
		s.mu.Lock()
		if err != nil {
			s.lost[agent] = unanswered{seq, job, s.now()}
		} else {
			delete(s.lost, agent)
		}
		s.mu.Unlock()
		if err != nil {
			return "", 0, err
		}
		sess.asking.last = a.GetLastSeq()
		switch {
		case a.GetJob() != job && try == 0: // the number was taken by a request whose answer the server did not get
			sess.asking.last = max(sess.asking.last, seq)
			continue
		case a.GetJob() != job:
			return "", 0, fmt.Errorf("%s answered request %d for %s, not %s", agent, seq, short(a.GetJob()), job)
		case a.GetRun() != "" && (!runName.MatchString(a.GetRun()) || jobOf(a.GetRun()) != job):
			return "", 0, fmt.Errorf("%s says that it started %s, which is not a run of %s", agent, short(a.GetRun()), job)
		case a.GetRun() != "":
			if a.GetStartedMs() > 0 { // before anybody looks at the run: the server may have an older one of its name
				if err := s.born(agent, a.GetRun(), a.GetStartedMs(), false); err != nil {
					return "", 0, fmt.Errorf("%s started %s, and the Upkeep server cannot store it: %w", agent, a.GetRun(), err)
				}
				s.noteAsked(agent, a.GetRun(), "", a.GetStartedMs()) // of an older agent, by the run's first message
			}
			s.log.Info(fmt.Sprintf("%s started %s, for %s", agent, a.GetRun(), by), "agent", agent, "run", a.GetRun(), "by", by,
				"reason", reason)
			return a.GetRun(), a.GetStartedMs(), nil
		case a.GetLastSeq() != seq && try == 0: // the server was behind, as after a restore: once more, with the next number
			continue
		}
		why := shown(a.GetRefused(), maxEventText)
		s.mu.Lock()
		delete(s.asked, agent)
		s.mu.Unlock()
		s.log.Info(fmt.Sprintf("%s refused %s, for %s: %s", agent, job, by, why), "agent", agent, "job", job, "by", by,
			"reason", reason)
		return "", 0, Refused{why}
	}
}

// unanswered says whether the agent's last request, by the number that the server knows, is one for job whose answer
// the server did not get, lately: then it is asked again.
func (s *Server) unanswered(agent, job string, last uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	u, ok := s.lost[agent]
	return ok && u.job == job && u.seq == last && s.now().Sub(u.at) < askAgainWithin
}

// answer waits for the answer to a request, and sends it again meanwhile: the agent may have dropped it, as one too many (decision 40). The same
// number gets the same answer, and starts nothing twice.
func (sess *session) answer(ctx context.Context, m *upkeepv1.ServerMsg) (*upkeepv1.Answer, error) {
	t := time.NewTimer(answerWithin)
	defer t.Stop()
	again := time.NewTicker(askAgainAfter)
	defer again.Stop()
	for {
		select {
		case a := <-sess.asking.answers:
			if a.GetSeq() == m.GetRequest().GetSeq() {
				return a, nil
			}
		case <-again.C:
			select {
			case sess.out <- m:
			default: // it takes nothing now
			}
		case <-t.C:
			return nil, fmt.Errorf("%s did not answer within %s; it may have started the job, which its runs show", sess.name,
				answerWithin)
		case <-sess.ctx.Done():
			return nil, fmt.Errorf("%s's stream ended before it answered; it may have started the job, which its runs show",
				sess.name)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// AbortRun asks an agent to abort a run, such as patch-15, for whoever by names and why. The run's messages say what
// became of it.
func (s *Server) AbortRun(agent, run, by, reason string) error {
	if err := (link.Msg{Abort: &link.Abort{Run: run, By: by, Reason: reason}}).Check(); err != nil {
		return err
	}
	sess := s.session(agent)
	if sess == nil || sess.ctx.Err() != nil {
		return ErrNotConnected
	}
	select {
	case sess.out <- &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Abort{Abort: &upkeepv1.Abort{Run: run, RequestedBy: by, Reason: reason}}}:
		s.log.Info(fmt.Sprintf("asked %s to abort %s, for %s", agent, run, by), "agent", agent, "run", run, "by", by, "reason", reason)
		return nil
	default:
		return fmt.Errorf("%s does not take its messages fast enough", agent)
	}
}

func (s *Server) session(agent string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[agent]
}

// answered passes an agent's answer to whoever waits for it. One that nobody waits for is dropped.
func (sess *session) answered(a *upkeepv1.Answer) {
	select {
	case sess.asking.answers <- a:
	default:
	}
}

// The most that the server keeps of what an agent says in an event: an agent's own are far shorter. And how far ahead of
// the server's its clock may be.
const (
	maxEventText = 4 << 10
	maxEventBy   = 2 * link.MaxBy // "the Upkeep server, for " and a name
	maxLineText  = 16 << 10       // of a line of output, as an agent cuts it: internal/runner's maxLine
	clockAhead   = time.Minute
)

// resultWord is how a run can have ended, also in a word that only a newer agent knows, but in none of serversOwn, nor in one that only
// looks like another, by its spaces.
var resultWord = regexp.MustCompile(`^[a-z]+( [a-z]+)*$`)

const maxResult = 32

// tidy makes a message of a run one that everybody's page can show, whatever the agent sent: the page has the events of
// all the agents together, by their times, and the last lines of a check that failed stand between other agents: so a line is one line.
func tidy(m *upkeepv1.RunMsg, now time.Time) {
	if ms := now.UnixMilli(); m.AtUnixMs < 0 || m.AtUnixMs > ms+clockAhead.Milliseconds() {
		m.AtUnixMs = ms
	}
	if l := m.GetLine(); l != nil {
		l.Text = clip(strings.ReplaceAll(l.Text, "\n", " "), maxLineText)
	}
	e := m.GetEvent()
	if e == nil {
		return
	}
	e.Text, e.By = shown(e.Text, maxEventText), shown(e.By, maxEventBy)
	if e.Lease != link.LeaseTaken && e.Lease != link.LeaseOver {
		e.Lease = ""
	}
	tidyFacts(e)
	if e.Step != "" && !stepName.MatchString(e.Step) {
		e.Step = short(e.Step)
	}
	if e.Result != "" && (len(e.Result) > maxResult || !resultWord.MatchString(e.Result) || slices.Contains(serversOwn, e.Result)) {
		e.Result = "unknown"
	}
}

// shown is a text of an agent's as a page can show it, at most n bytes of it, with a ? for what cannot be printed.
func shown(s string, n int) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) || r == '\n' || r == '\t' {
			return r
		}
		return '?'
	}, clip(s, n))
}

// stored stores a run's messages, and acknowledges them once the server has all of them up to the batch's last.
func (s *Server) stored(sess *session, r *upkeepv1.RunMsgs) error {
	if r.GetFirst() == 0 || len(r.GetMsgs()) == 0 || !runName.MatchString(r.GetRun()) {
		return errors.New("a run's messages without a number, or with a name that is not a run's, such as patch-15")
	}
	began := r.GetBeganMs()
	if r.GetFirst() == 1 {
		began = r.GetMsgs()[0].GetAtUnixMs() // as the agent has it, which tidy may change
	}
	for _, m := range r.GetMsgs() {
		if l := m.GetLine(); l != nil && l.GetCommand() < 1 { // the store would have it as an event, which tidy has not seen
			return errors.New("a line of output without its command's number")
		}
		tidy(m, s.now())
	}
	var upto uint64
	_, known, err := s.store.Run(sess.name, r.GetRun())
	if err == nil && !known && r.GetFirst() == 1 {
		known, err = true, s.mayBegin(sess.name)
	}
	// A batch from the middle of a run that the server has nothing of is asked for again from the first message.
	if err == nil && known && began > 0 {
		err = s.born(sess.name, r.GetRun(), began, true)
	}
	if err == nil {
		err = s.putAside(sess.name, r.GetRun(), func(may bool) (string, error) {
			return s.store.Restored(sess.name, r.GetRun(), r.GetFirst(), r.GetMsgs(), s.now().UnixMilli(), may)
		})
	}
	if by := r.GetMsgs()[0].GetEvent().GetBy(); err == nil && r.GetFirst() == 1 && by != "" { // before anybody can read who asked
		s.noteAsked(sess.name, r.GetRun(), by, began)
	}
	if err == nil {
		upto, err = s.keep(sess.name, r)
	}
	if err != nil {
		if s.agentSays(sess.name, aboutMessages) {
			s.log.Warn(fmt.Sprintf("cannot store %s's messages of %s; it sends them again", sess.name, r.GetRun()), "agent", sess.name,
				"run", r.GetRun(), "error", err)
		}
		return nil
	}
	// The acknowledgement says all that the server has, which only grows. Fewer than the agent sent before these means a
	// gap, as when messages it acknowledged were lost, and the agent sends again from upto+1.
	if upto < r.GetFirst()-1 {
		if s.agentSays(sess.name, aboutMessages) {
			s.log.Warn(fmt.Sprintf("has %d of %s's messages of %s, and got them from %d on; asked for the rest again", upto, sess.name,
				r.GetRun(), r.GetFirst()), "agent", sess.name, "run", r.GetRun())
		}
	} else {
		s.news.tell(sess.name, r.GetRun())
		for _, m := range r.GetMsgs() {
			// A success clears the agent's part of a schedule's block, unless the run of an older agent only unblocked it (decision 23).
			if e := m.GetEvent(); e.GetResult() == "succeeded" && e.GetUnblocks() == "" && s.sched != nil {
				s.sched.succeeded(sess.name, jobOf(r.GetRun()), r.GetRun())
			}
		}
	}
	select {
	case sess.out <- &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Ack{Ack: &upkeepv1.Ack{Run: r.GetRun(), Upto: upto}}}:
	default: // the agent sends them again
	}
	return nil
}

// news wakes whoever follows a run when its messages come.
type news struct {
	mu   sync.Mutex
	runs map[[2]string]*waiters
}

type waiters struct {
	c chan struct{}
	n int
}

// wait is closed when the run's next messages are stored. done is called when the caller no longer waits.
func (n *news) wait(agent, run string) (c <-chan struct{}, done func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.runs == nil {
		n.runs = map[[2]string]*waiters{}
	}
	k := [2]string{agent, run}
	w := n.runs[k]
	if w == nil {
		w = &waiters{c: make(chan struct{})}
		n.runs[k] = w
	}
	w.n++
	return w.c, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if w.n--; w.n == 0 && n.runs[k] == w {
			delete(n.runs, k)
		}
	}
}

func (n *news) tell(agent, run string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	k := [2]string{agent, run}
	if w := n.runs[k]; w != nil {
		close(w.c)
		delete(n.runs, k)
	}
}

// memoryStore keeps the runs' messages in memory, for tests: they are lost when the server stops, and it keeps them all.
type memoryStore struct {
	mu       sync.Mutex
	runs     map[[2]string][]*upkeepv1.RunMsg
	when     map[[2]string]int64     // when they were born
	seen     map[[2]string]int64     // when the server first heard of them
	asked    map[[2]string][]askedAt // for whom the server asked for them
	people   map[string]string       // whose each name is
	versions map[[2]string]string    // each agent's configs, by their hashes
	ranWith  map[[2]string]string    // the hash of each run's config
	turns    map[[2]string]*TurnOf   // the schedule's run of which each was a turn, once that has ended
	under    map[[2]string]bool      // those that passed there
	memorySchedules
}

// NewMemoryStore keeps the runs' messages until the server stops.
func NewMemoryStore() Store {
	return &memoryStore{runs: map[[2]string][]*upkeepv1.RunMsg{}, when: map[[2]string]int64{},
		seen: map[[2]string]int64{}, asked: map[[2]string][]askedAt{}, people: map[string]string{}, versions: map[[2]string]string{},
		ranWith: map[[2]string]string{}, turns: map[[2]string]*TurnOf{}, under: map[[2]string]bool{}}
}

func (m *memoryStore) SaveRun(r *SchedRun) error {
	if r.Ended != 0 {
		r, _ = r.followed(m.Follow)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range r.Agents {
		if k := [2]string{t.Agent, t.Run}; r.Ended != 0 && m.askedBy(k, r.Schedule) {
			m.turns[k] = &TurnOf{r.Schedule, r.N}
		}
	}
	return m.memorySchedules.SaveRun(r)
}

// askedBy is as the database's, with m.mu held.
func (m *memoryStore) askedBy(k [2]string, schedule string) bool {
	return len(m.runs[k]) > 0 && slices.ContainsFunc(m.askedFor(k), func(by string) bool {
		by, _, _ = strings.Cut(by, ",")
		return by == "schedule "+schedule
	})
}

func (m *memoryStore) SaveEntry(e Entry) error {
	if e.Kind == actRun {
		if r, _ := m.SchedRun(e.Schedule, e.N); r != nil {
			m.mu.Lock()
			for _, t := range r.Agents {
				k := [2]string{t.Agent, t.Run}
				m.under[k] = passed(t.State) && m.askedBy(k, e.Schedule)
			}
			m.mu.Unlock()
		}
	}
	return m.memorySchedules.SaveEntry(e)
}

func (m *memoryStore) TurnOf(agent, run string) (*TurnOf, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.turns[[2]string{agent, run}], nil
}

func (m *memoryStore) Add(agent, run string, first uint64, msgs []*upkeepv1.RunMsg, config string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := [2]string{agent, run}
	have := uint64(len(m.runs[k]))
	if first <= have+1 && first-1+uint64(len(msgs)) > have {
		if have == 0 || m.ranWith[k] == "" && info(run, m.runs[k]).Result == "" {
			m.ranWith[k] = config
		}
		m.runs[k] = append(m.runs[k], msgs[have+1-first:]...)
	}
	return uint64(len(m.runs[k])), nil
}

func (m *memoryStore) Messages(agent, run string, from uint64, limit int) ([]Numbered, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := m.runs[[2]string{agent, run}]
	var page []Numbered
	for n := max(from, 1); n <= uint64(len(all)) && len(page) < limit; n++ {
		if !saysNothing(all[n-1]) {
			page = append(page, Numbered{n, all[n-1]})
		}
	}
	return page, nil
}

func (m *memoryStore) Run(agent, run string) (RunInfo, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msgs := m.runs[[2]string{agent, run}]
	if len(msgs) == 0 {
		return RunInfo{}, false, nil
	}
	r := info(run, msgs)
	r.n = uint64(len(msgs))
	return r, true, nil
}

func info(run string, msgs []*upkeepv1.RunMsg) RunInfo {
	r := RunInfo{Run: run, Started: msgs[0].GetAtUnixMs()}
	for _, m := range msgs {
		if as := m.GetEvent().GetResult(); ends(r.Result, as) {
			if r.Result == "" {
				r.unblocks, r.changed, r.unchanged = m.GetEvent().GetUnblocks() != "", hasChanged(m.GetEvent()), saysUnchanged(m.GetEvent())
			}
			r.Ended, r.Result = m.GetAtUnixMs(), as
		}
	}
	return r
}

func (m *memoryStore) Unended(agent string, limit int) (map[string]uint64, error) {
	runs, err := m.Runs(context.Background(), RunQuery{Agent: agent, Limit: math.MaxInt})
	open := map[string]uint64{}
	for _, r := range runs {
		if r.Result == "" && len(open) < limit {
			m.mu.Lock()
			open[r.Run] = uint64(len(m.runs[[2]string{agent, r.Run}]))
			m.mu.Unlock()
		}
	}
	return open, err
}

func (m *memoryStore) JobRuns(ctx context.Context, agent, job string, each int) ([]RunInfo, error) {
	all, err := m.Runs(ctx, RunQuery{Agent: agent, Limit: math.MaxInt})
	n := map[string]int{}
	return slices.DeleteFunc(all, func(r RunInfo) bool {
		j := jobOf(r.Run)
		n[j]++
		return job != "" && j != job || n[j] > each
	}), err
}

func (m *memoryStore) LastRuns(agent string, results ...string) ([]RunInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	last := map[string]RunInfo{}
	for k, msgs := range m.runs {
		if k[0] != agent || len(msgs) == 0 {
			continue
		}
		r := info(k[1], msgs)
		if len(results) > 0 && !slices.Contains(results, r.Result) {
			continue
		}
		if was, ok := last[jobOf(r.Run)]; r.Result != "" && (!ok || r.Started > was.Started) {
			last[jobOf(r.Run)] = r
		}
	}
	return slices.Collect(maps.Values(last)), nil
}

func (m *memoryStore) LastChange(agent string, jobs []string) (change, idle *RunInfo, err error) {
	all, err := m.Runs(context.Background(), RunQuery{Agent: agent, Limit: math.MaxInt})
	for _, r := range all {
		r.Agent = ""
		switch {
		case !slices.Contains(jobs, jobOf(r.Run)):
		case r.changed:
			return &r, idle, err
		case idle == nil && !r.unblocks && slices.Contains(passes, r.Result):
			idle = &r
		}
	}
	return nil, idle, err
}

func (m *memoryStore) Newest(agent, job string, results ...string) (*RunInfo, error) {
	all, err := m.Runs(context.Background(), RunQuery{Agent: agent, Limit: math.MaxInt})
	for _, r := range all {
		if !r.unblocks && jobOf(r.Run) == job && (slices.Contains(results, r.Result) || len(results) == 0 && r.Result != "") {
			r.Agent = ""
			return &r, err
		}
	}
	return nil, err
}

// jobOf is a run's job: patch for patch-15.
func jobOf(run string) string {
	if i := strings.LastIndexByte(run, '-'); i > 0 {
		return run[:i]
	}
	return run
}

// What the scheduler needs of the server, besides ask.
func (s *Server) connected(agent string) bool { return s.session(agent) != nil }

// view has nothing of whoever is not in the list any more, as if the server had just started: what such a one said of its group counts for nobody.
func (s *Server) view() known {
	s.mu.Lock()
	defer s.mu.Unlock()
	listed := s.list.Load().has
	k := known{listed: listed, configs: maps.Clone(s.configs), said: maps.Clone(s.said), quarantined: map[string]bool{}}
	maps.DeleteFunc(k.configs, func(a string, _ *AgentConfig) bool { return !listed(a) })
	for a, h := range s.held {
		k.quarantined[a] = h.Quarantined != nil
	}
	return k
}

func (s *Server) follow(t Turn) (Turn, string, error) { return s.store.Follow(t) }

// unchanged says whether an agent's run ended as failed, its agent said with that end that the run did not change the machine, and the run
// began with the config of that hash. It is false also when the agent did not say, and when the store cannot say, so that a schedule then
// takes the failure as one that changed the machine.
func (s *Server) unchanged(agent, run, config string) bool {
	r, ok, err := s.store.Run(agent, run)
	if err != nil || !ok || r.Result != "failed" || !r.unchanged {
		return false
	}
	began, err := s.store.VersionOf(agent, run)
	return err == nil && config != "" && began == config
}

// remindOf is how many runs without an end the server reminds an agent of. An agent runs one job at a time.
const remindOf = 10

// remind tells an agent that connects what the server has of each of its runs that it knows no end of. Mostly that is the one
// that goes on. After the server was put back from a copy it can be one whose end the agent handed in after the copy was made:
// the agent then sends it again, or says that it has nothing of it. Otherwise a schedule would wait for it for ever.
func (s *Server) remind(sess *session) {
	runs, err := s.store.Unended(sess.name, remindOf)
	if err != nil {
		if s.agentSays(sess.name, aboutStream) {
			s.log.Warn(fmt.Sprintf("cannot read which runs of %s have not ended: %v", sess.name, err), "agent", sess.name, "error", err)
		}
		return
	}
	if s.sched != nil {
		for _, run := range s.sched.follows(sess.name) { // it may not be among the latest, and the copy may be from before its first message
			if r, _, err := s.store.Run(sess.name, run); err == nil && r.Result == "" {
				runs[run] = r.n
			}
		}
	}
	for run, n := range runs {
		select {
		case sess.out <- &upkeepv1.ServerMsg{Msg: &upkeepv1.ServerMsg_Ack{Ack: &upkeepv1.Ack{Run: run, Upto: n, Unended: true}}}:
		default:
		}
	}
}

func (s *Server) wait(agent, run string) (<-chan struct{}, func()) { return s.news.wait(agent, run) }
