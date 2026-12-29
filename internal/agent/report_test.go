package agent

import (
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// posts is upkeep-connect as the reporter sees it: what it took, and whether it takes the next.
type posts struct {
	mu    sync.Mutex
	got   []link.Status
	takes bool
}

func (p *posts) post(m link.Msg) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.takes {
		return false
	}
	p.got = append(p.got, *m.Status)
	return true
}

func (p *posts) taken() []link.Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]link.Status(nil), p.got...)
}

func TestReport(t *testing.T) {
	at := time.UnixMilli(1_800_000_000_000)
	patch15 := runner.RunID{Job: "patch", Number: 15}
	var st jobs.State
	for i := range link.MaxBlocked + 2 {
		st.Blocked = append(st.Blocked, jobs.Block{Run: runner.RunID{Job: "j", Number: uint64(i + 1)}, Why: "failed", Since: at})
	}
	st.Blocked[1].Step = "post-check"
	st.Blocked[0].Why = "line\none\x00" + strings.Repeat("é", link.MaxStatusText)
	st.Reboot = &jobs.PendingReboot{Run: patch15, Step: "reboot", Since: at.Add(time.Second)}
	st.Lease = &jobs.Lease{Group: "web", Mine: &lease.Lease{Run: patch15, Since: at.Add(2 * time.Second)}, Waits: "b.example.com has it"}
	st.Again = []jobs.Again{{Job: "look"}, {Job: "patch", From: at.Add(time.Hour), Run: patch15}}
	var mu sync.Mutex
	const why = "no key for b.example.com"
	p := &posts{takes: true}
	r := newReporter(func() jobs.State { mu.Lock(); defer mu.Unlock(); return st }, why, p.post)

	r.report()
	got := p.taken()
	if len(got) != 1 {
		t.Fatalf("sent %d", len(got))
	}
	s := got[0]
	if len(s.Blocked) != link.MaxBlocked || s.MoreBlocked != 2 || s.Blocked[1].Run != "j-2" || s.Blocked[0].Step != "" || s.Blocked[1].Step != "post-check" || s.Blocked[1].Since != at.UnixMilli() {
		t.Errorf("blocked: %+v, %d more", s.Blocked, s.MoreBlocked)
	}
	if why := s.Blocked[0].Why; len(why) > link.MaxStatusText || !strings.HasPrefix(why, "line?one?é") || !strings.HasSuffix(why, "...") {
		t.Errorf("why: %q", why)
	}
	if want := (link.Reboot{Run: "patch-15", Step: "reboot", Since: at.UnixMilli() + 1000}); s.Reboot == nil || *s.Reboot != want {
		t.Errorf("reboot: %+v", s.Reboot)
	}
	if want := (link.LeaseState{Run: "patch-15", Since: at.UnixMilli() + 2000, Waits: "b.example.com has it"}); s.Lease == nil || *s.Lease != want {
		t.Errorf("lease: %+v", s.Lease)
	}
	if want := []link.Again{{Job: "look"}, {Job: "patch", From: at.UnixMilli() + 3_600_000, Run: "patch-15"}}; !slices.Equal(s.Again, want) {
		t.Errorf("again: %+v", s.Again)
	}
	if s.NoLease != why {
		t.Errorf("no lease: %q", s.NoLease)
	}
	if err := (link.Msg{Status: &s}).Check(); err != nil {
		t.Errorf("upkeep-connect would not take it: %v", err)
	}

	r.report()
	if n := len(p.taken()); n != 1 {
		t.Fatalf("sent the same again: %d", n)
	}
	r.again()
	r.report()
	if n := len(p.taken()); n != 2 {
		t.Fatalf("not sent again to a new upkeep-connect: %d", n)
	}

	// Nothing taken is sent again at the next look.
	mu.Lock()
	st.Blocked, st.Reboot = nil, nil
	st.Lease = &jobs.Lease{Group: "web", Mine: &lease.Lease{Run: patch15, Since: at}, Held: true}
	st.Again = make([]jobs.Again, link.MaxConfigJobs+1) // more than the server knows of any agent
	mu.Unlock()
	p.takes = false
	r.report()
	p.takes = true
	r.report()
	got = p.taken()
	if len(got) != 3 || got[2].Blocked != nil || got[2].Reboot != nil || got[2].Lease == nil || !got[2].Lease.Held || got[2].Again != nil {
		t.Fatalf("got %+v", got)
	}

	// The reboot that the agent asks for is said at once, and until another event of that run says it did not happen.
	r.Event(jobs.Event{Run: patch15, At: at.Add(time.Minute), Reboots: true})
	got = p.taken()
	if len(got) != 4 || got[3].Rebooting != at.Add(time.Minute).UnixMilli() || got[3].Lease == nil {
		t.Fatalf("got %+v", got)
	}
	r.Event(jobs.Event{Run: patch15, At: at.Add(2 * time.Minute), Reboots: true, Bad: true})
	r.Event(jobs.Event{Run: runner.RunID{Job: "other", Number: 1}, At: at.Add(2 * time.Minute)})
	r.report()
	if got = p.taken(); len(got) != 4 {
		t.Fatalf("got %+v", got)
	}
	r.Event(jobs.Event{Run: patch15, At: at.Add(3 * time.Minute), Text: "step reboot: not rebooted"})
	r.report()
	if got = p.taken(); len(got) != 5 || got[4].Rebooting != 0 {
		t.Fatalf("got %+v", got)
	}

	// A single's lease says nothing, unless it is one that root took while the machine was in a group.
	for i, job := range []string{"patch", lease.JobByHand} {
		mu.Lock()
		st.Lease = &jobs.Lease{Mine: &lease.Lease{Run: runner.RunID{Job: job, Number: 1}, Since: at}, Held: true, Checks: jobs.ChecksCut}
		mu.Unlock()
		r.report()
		if got = p.taken(); len(got) != 6+i || (got[5+i].Lease != nil) != (job == lease.JobByHand) || i == 1 && got[6].Lease.Checks != "cut off" {
			t.Fatalf("%s: got %+v", job, got)
		}
	}
}

// Before the first report, the reboot is noted, and the first report says it.
func TestReportRebootFirst(t *testing.T) {
	p := &posts{takes: true}
	r := newReporter(func() jobs.State { return jobs.State{} }, "", p.post)
	at := time.UnixMilli(1_800_000_000_000)
	r.Event(jobs.Event{Run: runner.RunID{Job: "patch", Number: 1}, At: at, Reboots: true})
	if n := len(p.taken()); n != 0 {
		t.Fatalf("sent %d before the first report", n)
	}
	r.report()
	if got := p.taken(); len(got) != 1 || got[0].Rebooting != at.UnixMilli() {
		t.Fatalf("got %+v", got)
	}
}

// The report goes to upkeep-connect while it is not connected to the server too, and again after the settings to each
// upkeep-connect that connects.
func TestWireStatus(t *testing.T) {
	k := newKnown(t)
	w := newWired(t, newMember(t, k, "a.example.com"), "upkeep.example.com:8443")
	r := newReporter(func() jobs.State { return jobs.State{} }, "", w.post)
	w.reports(func() { r.again(); r.report() })
	for range 2 {
		conn, err := net.Dial("unix", w.path)
		if err != nil {
			t.Fatal(err)
		}
		f := &fakeConnect{t: t, conn: conn, r: link.NewReader(conn, link.ToConnect, link.KindSettings|link.KindLease|link.KindStatus)}
		if m := f.read(); m.Settings == nil {
			t.Fatalf("first: %+v", m)
		}
		if m := f.read(); m.Status == nil || m.Status.Rebooting != 0 {
			t.Fatalf("then: %+v", m)
		}
		if w.Down() == "" {
			t.Fatal("connected to the server")
		}
		if !w.post(link.Msg{Status: &link.Status{Rebooting: 1}}) {
			t.Fatal("a report was not taken while upkeep-connect is not connected to the server")
		}
		if m := f.read(); m.Status == nil || m.Status.Rebooting != 1 {
			t.Fatalf("got %+v", m)
		}
		if w.post(link.Msg{Runs: &link.Runs{Run: "patch-1", First: 1}}) {
			t.Fatal("a run's messages were taken while upkeep-connect is not connected to the server")
		}
		conn.Close()
	}
}

// A time that the agent does not know is 0 in the report, which the server takes, rather than one before 1970.
func TestReportUnknownTime(t *testing.T) {
	r := reporter{noLease: "no key"}
	if s := r.build(jobs.State{NoLease: "one left"}); s.NoLease != "one left" {
		t.Errorf("no lease: %q", s.NoLease)
	}
	if s := r.build(jobs.State{}); s.NoLease != "" { // it is in no group
		t.Errorf("a single: no lease: %q", s.NoLease)
	}
	s := r.build(jobs.State{Blocked: []jobs.Block{{Run: runner.RunID{Job: "patch", Number: 1}, Why: "failed"}},
		Reboot: &jobs.PendingReboot{Run: runner.RunID{Job: "patch", Number: 1}, Step: "reboot"}})
	if s.Blocked[0].Since != 0 || s.Reboot.Since != 0 || s.Check() != nil {
		t.Errorf("%+v", s)
	}
	// Only root can end this one, and with another command than any other. The web interface has it from here, also with the longest name.
	name := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
	why := "the machine had the lease for it, or may have had it, and does not know how that ended: it was rebuilt, restored from a backup, or went down while it asked for the lease"
	for _, told := range []string{". app02.example.com says so", ". Times that it was told of others: 499. Its log has each, and the last: pg #1"} {
		s = r.build(jobs.State{Blocked: []jobs.Block{{Run: runner.RunID{Job: "gone", Number: 1}, Forget: name, Why: why + told}}})
		if b := s.Blocked[0]; !strings.HasSuffix(b.Why, told) || !strings.HasSuffix(b.Then, "run on "+name+", as root: sudo upkeep-agent lease forget "+name) || s.Check() != nil {
			t.Errorf("%+v, %v", b, s.Check())
		}
	}
}
