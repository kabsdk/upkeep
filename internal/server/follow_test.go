package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// Which run a schedule's turn follows, and what names a run, once another one has taken its name.

const followedRun = "patch-1"

type followServer struct {
	*Server
	t    *testing.T
	db   *SQLStore
	sess *session
}

func openFollow(t *testing.T, dir string) *followServer {
	t.Helper()
	w := newWorld(t, asideAgent)
	s, err := New(w.cfg, w.machine(), w.clock, testLog(w))
	if err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(filepath.Join(dir, DBFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	s.UseStore(st)
	sess := &session{name: asideAgent, ctx: t.Context(), out: make(chan *upkeepv1.ServerMsg, 16)}
	sess.asking.answers = make(chan *upkeepv1.Answer, 1)
	s.sessions[asideAgent] = sess
	s.marks[asideAgent] = true
	return &followServer{s, t, st, sess}
}

func (s *followServer) send(began int64, first uint64, messages ...*upkeepv1.RunMsg) uint64 {
	s.t.Helper()
	if err := s.stored(s.sess, &upkeepv1.RunMsgs{Run: followedRun, BeganMs: began, First: first, Msgs: messages}); err != nil {
		s.t.Fatal(err)
	}
	select {
	case m := <-s.sess.out:
		if m.GetAck() == nil || m.GetAck().GetUnended() {
			s.t.Fatalf("unexpected reply %v", m)
		}
		return m.GetAck().GetUpto()
	default:
		s.t.Fatal("no reply")
	}
	return 0
}

func (s *followServer) saveTurn(state string, ended int64) {
	s.t.Helper()
	r := &SchedRun{Schedule: "weekly", N: 1, Started: 900, Ended: ended, Settings: Schedule{Name: "weekly", Job: "patch", At: "02:00", Targets: []string{asideAgent}, AtOnce: 1, StopOnFailure: new(true)}, Agents: []Turn{{Agent: asideAgent, Run: followedRun, State: state, Started: 990, Ended: ended}}}
	if ended != 0 {
		r.Result = state
	}
	if err := s.db.SaveRun(r); err != nil {
		s.t.Fatal(err)
	}
}

func (s *followServer) resultOf(run string) string {
	s.t.Helper()
	r, ok, err := s.db.Run(asideAgent, run)
	if err != nil || !ok {
		s.t.Fatalf("missing %s: %v", run, err)
	}
	return r.Result
}

// The backup has a running schedule and its agent's first message. Later the
// agent loses its disk, runs a different patch-1 and sends that on reconnect.
func TestTurnFollowsItsRun(t *testing.T) {
	for _, rebuilt := range []bool{false, true} {
		name := "same agent data"
		if rebuilt {
			name = "rebuilt agent"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			old := openFollow(t, dir)
			old.send(1000, 1, event(1000, "started", ""))
			old.saveTurn(turnRunning, 0)
			var copy bytes.Buffer
			if _, err := Backup(dir, &copy); err != nil {
				t.Fatal(err)
			}
			old.send(1000, 2, event(1100, "failed", "failed"))
			if err := old.db.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := Restore(dir, &copy); err != nil {
				t.Fatal(err)
			}
			s := openFollow(t, dir)
			if err := s.sched.start(t.Context()); err != nil {
				t.Fatal(err)
			}
			s.remind(s.sess)
			select {
			case m := <-s.sess.out:
				a := m.GetAck()
				if !a.GetUnended() || a.GetRun() != followedRun || a.GetUpto() != 1 {
					t.Fatalf("reminder %v", a)
				}
			default:
				t.Fatal("no reminder")
			}
			wantState, wantRun := "failed", followedRun
			if rebuilt {
				wantState, wantRun = turnLost, "patch-1.1"
				s.send(3000, 1, event(3000, "different start", ""), event(3100, "succeeded", "succeeded"))
				if got := s.resultOf(wantRun); got != turnLost {
					t.Fatalf("archived result %q", got)
				}
			} else {
				s.send(1000, 1, event(1000, "started", ""), event(1100, "failed", "failed"))
			}
			for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(time.Millisecond) {
				r, err := s.db.SchedRun("weekly", 1)
				if err != nil || r == nil {
					t.Fatalf("missing schedule: %v", err)
				}
				if r.Ended == 0 {
					continue
				}
				turn := r.Agents[0]
				if turn.State != wantState || turn.Run != wantRun {
					t.Errorf("weekly #1 followed %s (%s), want %s (%s)", turn.Run, turn.State, wantRun, wantState)
				}
				return
			}
			t.Fatal("schedule never finished")
		})
	}
}

// After a reinstall the agent's clock is behind its previous clock. Its
// answer gets to the server before its first run message.
func TestTurnOfAnOlderClock(t *testing.T) {
	s := openFollow(t, t.TempDir())
	s.send(3000, 1, event(3000, "started", ""), event(3100, "succeeded", "succeeded"))
	go func() {
		q := (<-s.sess.out).GetRequest()
		s.sess.asking.answers <- &upkeepv1.Answer{Seq: q.Seq, LastSeq: q.Seq, Job: q.Job, Run: followedRun, StartedMs: 2000}
	}()
	run, err := s.Ask(t.Context(), asideAgent, "patch", "scheduler", "weekly")
	if err != nil {
		t.Fatal(err)
	}
	// The scheduler makes precisely this lookup just after Ask.
	_, result, err := s.follow(Turn{Agent: asideAgent, Run: run, Born: 2000, Started: time.Now().UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	s.send(2000, 1, event(2000, "different start", ""), event(2100, "failed", "failed"))
	if result != "" {
		t.Errorf("before first message scheduler sees %q, want pending. Actual new result %q", result, s.resultOf(run))
	}
}

func TestRestoredRunKeepsItsLinks(t *testing.T) {
	s := openFollow(t, t.TempDir())
	s.send(1000, 1, event(1000, "started", ""), event(1100, "failed", "failed"))
	s.saveTurn("failed", 1200)
	if err := s.db.SaveEntry(Entry{Agent: asideAgent, Run: followedRun, At: 1200, Kind: actAlert, Text: "patch failed"}); err != nil {
		t.Fatal(err)
	}
	// Restored agent still has the first message and its acknowledgement.
	if n := s.send(1000, 2, event(1500, "succeeded", "succeeded")); n != 0 {
		t.Fatalf("rewind to %d", n)
	}
	s.send(1000, 1, event(1000, "started", ""), event(1500, "succeeded", "succeeded"))
	if got := s.resultOf("patch-1.1"); got != "failed" {
		t.Fatalf("archived result %q", got)
	}
	r, err := s.db.SchedRun("weekly", 1)
	if err != nil || r == nil {
		t.Fatalf("missing schedule: %v", err)
	}
	if link := r.Agents[0].Run; link != "patch-1.1" {
		t.Errorf("failed turn links to %s (%s), want patch-1.1", link, s.resultOf(link))
	}
	entries, err := s.db.Entries(t.Context(), EntryQuery{Kinds: []string{actAlert}, Agent: asideAgent, Limit: 10})
	if err != nil || len(entries) != 1 {
		t.Fatalf("alert: %v %v", entries, err)
	}
	if link := entries[0].Run; link != "patch-1.1" {
		t.Errorf("failure alert links to %s (%s), want patch-1.1", link, s.resultOf(link))
	}
}

// A backup can capture one incomplete batch from each of many runs, even
// though only one job executes at a time. The agent has since handed them in.
func TestReminderOfAFollowedRun(t *testing.T) {
	s := openFollow(t, t.TempDir())
	s.send(1000, 1, event(1000, "started", ""))
	s.saveTurn(turnRunning, 0)
	for i := range remindOf {
		run := "backup-" + strconv.Itoa(i+1)
		if _, err := s.db.Add(asideAgent, run, 1, []*upkeepv1.RunMsg{event(int64(1100+i), "started", "")}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.sched.start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(s.sched.follows(asideAgent)) != 1 {
		t.Fatal("no waiting schedule")
	}
	s.remind(s.sess)
	n := len(s.sess.out)
	for i := 0; i < n; i++ {
		if a := (<-s.sess.out).GetAck(); a.GetRun() == followedRun && a.GetUnended() && a.GetUpto() == 1 {
			return
		}
	}
	t.Errorf("sent %d reminders, none for the run weekly #1 is waiting for", n)
}

// Which run a turn follows, by when it began. A machine that is restored in the middle of the run goes on with it: until its messages
// have come again, the server has only the older copy, and that one's end is not the turn's.
func TestFollow(t *testing.T) {
	s := openFollow(t, t.TempDir())
	turn := Turn{Agent: asideAgent, Run: followedRun, Born: 1000, Started: 500}
	follows := func(when, run, result string) {
		t.Helper()
		if now, res, err := s.follow(turn); err != nil || now.Run != run || res != result {
			t.Errorf("%s: %s, %q, %v; want %s, %q", when, now.Run, res, err, run, result)
		}
	}
	follows("of a run that it has not heard of", followedRun, "")
	s.send(1000, 1, event(1000, "started", ""), event(1100, "step one", ""))
	follows("while it goes on", followedRun, "")
	if n := s.send(1000, 2, event(1200, "another step", "")); n != 0 {
		t.Fatalf("the server has %d messages of the restored run", n)
	}
	follows("restored, and its messages have not come yet", followedRun, "")
	s.send(1000, 1, event(1000, "started", ""), event(1200, "another step", ""), event(1300, "succeeded", "succeeded"))
	follows("restored", followedRun, "succeeded")
	s.send(9000, 1, event(9000, "of a rebuilt machine", ""))
	follows("rebuilt since", followedRun+".2", "succeeded")
	turn.Born = 8000 // the agent said so, and its first messages were lost
	follows("whose beginning was lost", followedRun, "")
	turn.Started = time.Now().Add(time.Hour).UnixMilli()
	s.send(9000, 2, event(9100, "failed", "failed"))
	follows("of a clock that is behind, before it has sent anything", followedRun, "")
}

// Whoever wants only how a run ended need not read all of its output.
func TestLastMessages(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	var msgs []*upkeepv1.RunMsg
	for i := range 5 {
		msgs = append(msgs, &upkeepv1.RunMsg{AtUnixMs: int64(i + 1), Msg: &upkeepv1.RunMsg_Line{Line: &upkeepv1.OutputLine{Command: 1, Text: "x"}}})
	}
	if _, err := pp.srv.store.Add("a.example.com", "patch-1", 1, msgs, ""); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{"": "1 2 3 4 5", "?last=2": "4 5", "?last=5": "1 2 3 4 5", "?last=99": "1 2 3 4 5", "?last=2&from=5": "5", "?last=0": "1 2 3 4 5"} {
		_, body := pp.ask("GET", "/api/v1/agents/a.example.com/runs/patch-1/messages"+query, "", bearer(opToken))
		var got []string
		for line := range strings.Lines(body) {
			var m Msg
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			got = append(got, fmt.Sprint(m.N))
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %s", query, got, want)
		}
	}
	for _, query := range []string{"?last=-1", "?last=x"} {
		if status, body := pp.ask("GET", "/api/v1/agents/a.example.com/runs/patch-1/messages"+query, "", bearer(opToken)); status != 400 {
			t.Errorf("%s: %d %s", query, status, body)
		}
	}
}
