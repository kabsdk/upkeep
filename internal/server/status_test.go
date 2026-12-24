package server

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// full is a report with every part.
func full() *upkeepv1.AgentStatus {
	st := &upkeepv1.AgentStatus{Reboot: &upkeepv1.PendingReboot{Run: "patch-15", Step: "reboot", SinceMs: 2},
		Lease: &upkeepv1.LeaseState{Run: "patch-15", Held: true, SinceMs: 3}, RebootingSinceMs: 4,
		Certificates: []*upkeepv1.CertExpiry{{Use: "connection", UntilMs: 30}, {Use: "lease", UntilMs: 20}, {Use: "ca", UntilMs: 40}},
		Again:        []*upkeepv1.StartsAgain{{Job: "patch", Run: "patch-15", FromMs: 5}, {Job: "check", FromMs: 6}}, NoLease: strings.Repeat("é", maxStatusText/2)}
	for range maxBlocked {
		st.Blocked = append(st.Blocked, &upkeepv1.Blocked{Run: "patch-14", Step: "post-check", Why: strings.Repeat("é", maxStatusText/2), SinceMs: 1})
	}
	st.MoreBlocked = 2
	return st
}

func TestCheckStatus(t *testing.T) {
	got, err := checkStatus(full())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.again, []again{{"patch", "patch-15", 5}, {"check", "", 6}}) || len(got.noLease) != maxStatusText {
		t.Errorf("got %+v", got.again)
	}
	if len(got.blocked) != maxBlocked || got.moreBlocked != 2 || got.blocked[0].Run != "patch-14" || got.blocked[0].Step != "post-check" || got.blocked[0].Since != 1 ||
		*got.reboot != (RebootInfo{Run: "patch-15", Step: "reboot", Since: 2}) || *got.lease != (LeaseInfo{Run: "patch-15", Held: true, Since: 3}) ||
		got.rebooting != 4 || *got.expires != (CertInfo{"lease", 20}) {
		t.Errorf("got %+v", got)
	}
	for _, c := range []struct {
		name   string
		change func(*upkeepv1.AgentStatus)
	}{
		{"one blocked run too many", func(s *upkeepv1.AgentStatus) { s.Blocked = append(s.Blocked, s.Blocked[0]) }},
		{"more, when not all are told", func(s *upkeepv1.AgentStatus) { s.Blocked = s.Blocked[1:] }},
		{"far too many more", func(s *upkeepv1.AgentStatus) { s.MoreBlocked = 1<<20 + 1 }},
		{"a blocked run that isn't a run", func(s *upkeepv1.AgentStatus) { s.Blocked[2].Run = "../etc" }},
		{"a long reason", func(s *upkeepv1.AgentStatus) { s.Blocked[0].Why += "x" }},
		{"a reason that isn't text", func(s *upkeepv1.AgentStatus) { s.Blocked[0].Why = "a\x1b[2J" }},
		{"a reason that isn't UTF-8", func(s *upkeepv1.AgentStatus) { s.Blocked[0].Why = "a\xff" }},
		{"a blocked run before 1970", func(s *upkeepv1.AgentStatus) { s.Blocked[0].SinceMs = -1 }},
		{"a long step of a blocked run", func(s *upkeepv1.AgentStatus) { s.Blocked[0].Step = strings.Repeat("a", 33) }},
		{"a sentence for a step of a blocked run", func(s *upkeepv1.AgentStatus) { s.Blocked[0].Step = "nothing: the machine is fine" }},
		{"a step of a blocked run that isn't text", func(s *upkeepv1.AgentStatus) { s.Blocked[0].Step = "a\x1b[2J" }},
		{"a reboot without a run", func(s *upkeepv1.AgentStatus) { s.Reboot.Run = "" }},
		{"a step on two lines", func(s *upkeepv1.AgentStatus) { s.Reboot.Step = "a\nb" }},
		{"a long step", func(s *upkeepv1.AgentStatus) { s.Reboot.Step = strings.Repeat("a", 33) }},
		{"a lease for no run", func(s *upkeepv1.AgentStatus) { s.Lease.Run = "patch" }},
		{"a long wait", func(s *upkeepv1.AgentStatus) { s.Lease.Waits = strings.Repeat("x", maxStatusText+1) }},
		{"a reboot asked for before 1970", func(s *upkeepv1.AgentStatus) { s.RebootingSinceMs = -1 }},
		{"a job that may start again and isn't a job", func(s *upkeepv1.AgentStatus) { s.Again[0].Job = "Patch" }},
		{"a job that may start again twice", func(s *upkeepv1.AgentStatus) { s.Again[1].Job = "patch" }},
		{"a job that may start again before 1970", func(s *upkeepv1.AgentStatus) { s.Again[0].FromMs = -1 }},
		{"a job that may start again after 9999", func(s *upkeepv1.AgentStatus) { s.Again[0].FromMs = math.MaxInt64 }},
		{"a blocked run after 9999", func(s *upkeepv1.AgentStatus) { s.Blocked[0].SinceMs = 253402300800_000 }},
		{"a pending reboot after 9999", func(s *upkeepv1.AgentStatus) { s.Reboot.SinceMs = math.MaxInt64 }},
		{"a lease after 9999", func(s *upkeepv1.AgentStatus) { s.Lease.SinceMs = math.MaxInt64 }},
		{"a certificate until after 9999", func(s *upkeepv1.AgentStatus) { s.Certificates[2].UntilMs = math.MaxInt64 }},
		{"a job that may start again after what isn't a run", func(s *upkeepv1.AgentStatus) { s.Again[0].Run = "patch" }},
		{"more jobs that may start again than a config has", func(s *upkeepv1.AgentStatus) {
			for i := range maxJobs - 1 {
				s.Again = append(s.Again, &upkeepv1.StartsAgain{Job: fmt.Sprintf("job%d", i)})
			}
		}},
		{"a long reason for no lease", func(s *upkeepv1.AgentStatus) { s.NoLease += "x" }},
		{"a reason for no lease that isn't text", func(s *upkeepv1.AgentStatus) { s.NoLease = "a\nb" }},
		{"a certificate of another use", func(s *upkeepv1.AgentStatus) { s.Certificates[0].Use = "server" }},
		{"a certificate twice", func(s *upkeepv1.AgentStatus) { s.Certificates[1].Use = "connection" }},
		{"a certificate without an end", func(s *upkeepv1.AgentStatus) { s.Certificates[2].UntilMs = 0 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := full()
			c.change(st)
			if got, err := checkStatus(st); err == nil || !strings.HasPrefix(err.Error(), "a status with ") {
				t.Errorf("got %+v, %v", got, err)
			}
		})
	}
}

// helloWith is a Hello that says the agent's group and boot_timeout.
func helloWith(name, group string, members []string) *upkeepv1.AgentMsg {
	return &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Hello{Hello: &upkeepv1.Hello{Name: name, BootId: "b1", Version: "test",
		Config: &upkeepv1.AgentConfig{Group: group, Members: members, BootTimeoutMs: (10 * time.Minute).Milliseconds()}}}}
}

// One that doesn't say how it is may be blocked, so that comes before what the server can't read, and after what a person did.
func TestStatusWithoutTheAgentsWord(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	is := func(runs string) string {
		info := AgentInfo{Name: "a.example.com", Connected: true, Status: "online", RunsUnknown: runs}
		pp.srv.status(&info, "")
		return info.Status
	}
	if got := is("") + ", " + is("the disk"); got != "state unknown, state unknown" {
		t.Error(got)
	}
	pp.srv.mu.Lock()
	pp.srv.held = map[string]Held{"a.example.com": {Paused: &Pause{Action: Action{By: "ann"}}}}
	pp.srv.mu.Unlock()
	if got := is("the disk"); got != "paused" {
		t.Error(got)
	}
}

func statusMsg(st *upkeepv1.AgentStatus) *upkeepv1.AgentMsg {
	return &upkeepv1.AgentMsg{Msg: &upkeepv1.AgentMsg_Status{Status: st}}
}

// Each agent's status is the first of the spec's that is true, from what the server knows and what the agent says.
func TestAgentStatus(t *testing.T) {
	names := []string{"a.example.com", "b.example.com", "c.example.com", "d.example.com", "e.example.com"}
	pp := newPeople(t, names...)
	agents := func() map[string]AgentInfo {
		t.Helper()
		var got struct{ Agents []AgentInfo }
		_, body := pp.get("GET", "/api/v1/agents", "op-token-of-at-least-32-characters")
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatalf("%v %s", err, body)
		}
		out := map[string]AgentInfo{}
		for _, a := range got.Agents {
			out[strings.TrimSuffix(a.Name, ".example.com")] = a
		}
		return out
	}
	ends, cuts := map[string]chan error{}, map[string]func(){}
	open := func(name string, hello *upkeepv1.AgentMsg) *fake {
		t.Helper()
		f, cut := pp.fake(name, false)
		cuts[name] = cut
		was := pp.session(name)
		end := make(chan error, 1)
		ends[name] = end
		go func() { end <- pp.srv.Session(f) }()
		f.give(t, hello)
		if w := f.next(t).GetWelcome(); w == nil || !w.GetTakesStatus() {
			t.Fatalf("%s: no Welcome that takes a status: %v", name, w)
		}
		pp.opened(name, was)
		return f
	}
	// says gives a report, and waits until the server has it.
	says := func(f *fake, name string, st *upkeepv1.AgentStatus) {
		t.Helper()
		was := pp.srv.statusFor(name)
		f.give(t, statusMsg(st))
		deadline := time.Now().Add(5 * time.Second)
		for pp.srv.statusFor(name) == was {
			if time.Now().After(deadline) {
				t.Fatalf("the server doesn't have %s's report", name)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	now := pp.clock().UnixMilli()
	later := pp.clock().Add(365 * 24 * time.Hour).UnixMilli()
	certs := []*upkeepv1.CertExpiry{{Use: "connection", UntilMs: later}}
	web := []string{"a.example.com", "b.example.com"}

	a := open("a.example.com", helloWith("a.example.com", "web", web))
	says(a, "a.example.com", &upkeepv1.AgentStatus{Blocked: []*upkeepv1.Blocked{{Run: "patch-14", Step: "post-check", Why: "the closing check failed", SinceMs: now}},
		Lease: &upkeepv1.LeaseState{Run: "patch-14", Held: true, SinceMs: now - 1}, Certificates: certs})
	bHello := helloWith("b.example.com", "web", web)
	bHello.GetHello().Config.RebootWindow = "02:00-05:00"
	b := open("b.example.com", bHello)
	says(b, "b.example.com", &upkeepv1.AgentStatus{Reboot: &upkeepv1.PendingReboot{Run: "patch-3", Step: "reboot", SinceMs: now},
		Lease: &upkeepv1.LeaseState{Run: "patch-3", SinceMs: now, Waits: "a.example.com has the lease"}, Certificates: certs})
	open("c.example.com", helloWith("c.example.com", "db", []string{"c.example.com", "e.example.com"}))
	open("e.example.com", helloWith("e.example.com", "db", []string{"e.example.com", "c.example.com"}))
	d := open("d.example.com", helloWith("d.example.com", "", nil))
	says(d, "d.example.com", &upkeepv1.AgentStatus{RebootingSinceMs: now, Certificates: certs,
		Lease: &upkeepv1.LeaseState{Run: "patch-9", Held: true, SinceMs: now}})
	dSaid := pp.clock().UnixMilli()

	got := agents()
	if x := got["a"]; x.Status != "blocked" || len(x.Blocked) != 1 || x.Blocked[0] != (BlockInfo{"patch-14", "post-check", "the closing check failed", now}) ||
		x.Lease == nil || !x.Lease.Held || x.Expires != nil || x.ConnectedSince != now {
		t.Errorf("a: %+v", x)
	}
	if x := got["b"]; x.Status != "reboot pending" || x.Reboot == nil || *x.Reboot != (RebootInfo{"patch-3", "reboot", now, "02:00-05:00"}) ||
		x.Lease == nil || x.Lease.Held || x.Lease.Waits != "a.example.com has the lease" {
		t.Errorf("b: %+v", x)
	}
	if x, y := got["c"], got["e"]; x.Status != "config differs" || y.Status != "config differs" || x.DiffersIn != "db" ||
		!strings.Contains(x.StateUnknown, "hasn't said it since it connected") || got["a"].StateUnknown != "" {
		t.Errorf("c: %+v, e: %+v", x, y)
	}
	if x := got["d"]; x.Status != "online" || x.DownSince != 0 {
		t.Errorf("d: %+v", x)
	}

	// A certificate that expires within 30 days comes before a pending reboot; a run that goes on, before both.
	says(b, "b.example.com", &upkeepv1.AgentStatus{Reboot: &upkeepv1.PendingReboot{Run: "patch-3", Step: "reboot", SinceMs: now},
		Certificates: []*upkeepv1.CertExpiry{{Use: "connection", UntilMs: later}, {Use: "ca", UntilMs: pp.clock().Add(29 * 24 * time.Hour).UnixMilli()}}})
	if x := agents()["b"]; x.Status != "certificate expires" || x.Expires == nil || x.Expires.Use != "ca" {
		t.Errorf("b: %+v", x)
	}
	if _, err := pp.srv.store.Add("b.example.com", "patch-4", 1, []*upkeepv1.RunMsg{{AtUnixMs: now,
		Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: "started"}}}}, ""); err != nil {
		t.Fatal(err)
	}
	if x := agents()["b"]; x.Status != "running" || x.Expires == nil || x.Expires.Use != "ca" {
		t.Errorf("b: %+v", x)
	}
	// One that is blocked says so first, and that its certificate expires too.
	says(a, "a.example.com", &upkeepv1.AgentStatus{Blocked: []*upkeepv1.Blocked{{Run: "patch-14", Why: "x", SinceMs: now}},
		Certificates: []*upkeepv1.CertExpiry{{Use: "lease", UntilMs: pp.clock().Add(29 * 24 * time.Hour).UnixMilli()}}})
	if x := agents()["a"]; x.Status != "blocked" || x.Expires == nil || x.Expires.Use != "lease" {
		t.Errorf("a: %+v", x)
	}
	// Also while a run goes on, such as its unblock.
	if _, err := pp.srv.store.Add("a.example.com", "patch-15", 1, []*upkeepv1.RunMsg{{AtUnixMs: now,
		Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: "started"}}}}, ""); err != nil {
		t.Fatal(err)
	}
	if x := agents()["a"]; x.Status != "blocked" || x.Running == nil {
		t.Errorf("a: %+v", x)
	}

	// Down after it said that it asked for the reboot, until its boot_timeout has passed; then lost.
	cuts["d.example.com"]()
	<-ends["d.example.com"]
	// What it said last stays beside its status, as it said it then: such as that it has the lease.
	if x := agents()["d"]; x.Status != "down" || x.ConnectedSince != 0 || x.DownSince != now || x.LostSince != 0 || x.SaidAt != dSaid ||
		x.Lease == nil || !x.Lease.Held || x.StateUnknown != "" {
		t.Errorf("d: %+v", x)
	}
	pp.wait(10*time.Minute - time.Millisecond)
	if x := agents()["d"]; x.Status != "down" {
		t.Errorf("d: %+v", x)
	}
	pp.wait(time.Millisecond)
	if x := agents()["d"]; x.Status != "lost" || x.DownSince != 0 || x.LostSince == 0 || x.Lease == nil || x.SaidAt != dSaid {
		t.Errorf("d: %+v", x)
	}

	// A new stream says nothing of the old one's report until the agent reports again; one on an old stream doesn't count.
	old, oldEnd := pp.session("a.example.com"), ends["a.example.com"]
	a2 := open("a.example.com", helloWith("a.example.com", "web", web))
	if x := agents()["a"]; x.Status != "running" || x.Blocked != nil || x.Lease != nil {
		t.Errorf("a on a new stream: %+v", x)
	}
	pp.srv.reported(old, full())
	if x := agents()["a"]; x.Blocked != nil {
		t.Errorf("a took the old stream's report: %+v", x)
	}
	<-oldEnd // the old stream ended when the new one took its place

	// A report that the server can't use is dropped with a warning, once on the stream whatever the problems, and the
	// stream goes on: the lease runs through it. The page has the latest reason.
	bad := full()
	bad.Blocked[0].Run = "rm -rf /"
	for range 2 {
		a2.give(t, statusMsg(bad))
	}
	a2.give(t, statusMsg(&upkeepv1.AgentStatus{Certificates: []*upkeepv1.CertExpiry{{Use: "connection", UntilMs: -1}}}))
	refused := func() string {
		if st := pp.srv.statusFor("a.example.com"); st != nil {
			return st.refused
		}
		return ""
	}
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(refused(), "certificate"); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the server didn't drop the report: %q", refused())
		}
	}
	if x := agents()["a"]; x.Status != "running" || x.Blocked != nil ||
		x.StateUnknown != "what it said of its state can't be used: a status with its connection certificate without an end" {
		t.Errorf("a after a report that can't be used: %+v", x)
	}
	if n := strings.Count(pp.logs.String(), "a.example.com says something of its state that the server can't use"); n != 1 {
		t.Errorf("%d warnings, not one on the stream:\n%s", n, pp.logs)
	}
	says(a2, "a.example.com", &upkeepv1.AgentStatus{Blocked: []*upkeepv1.Blocked{{Run: "patch-14", Why: "x", SinceMs: now}}})
	if x := agents()["a"]; x.Status != "blocked" || x.StateUnknown != "" {
		t.Errorf("a after a good report: %+v", x)
	}
	select {
	case err := <-ends["a.example.com"]:
		t.Errorf("the stream ended: %v", err)
	default:
	}

	// Down is counted from no later than when the server heard of the reboot, whatever the agent's clock says.
	d2 := open("d.example.com", helloWith("d.example.com", "", nil))
	heard := pp.clock().UnixMilli()
	d2.give(t, statusMsg(&upkeepv1.AgentStatus{RebootingSinceMs: pp.clock().Add(365 * 24 * time.Hour).UnixMilli()}))
	for deadline := time.Now().Add(5 * time.Second); pp.srv.statusFor("d.example.com") == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the server doesn't have d's report")
		}
	}
	cuts["d.example.com"]()
	<-ends["d.example.com"]
	if x := agents()["d"]; x.Status != "down" || x.DownSince != heard {
		t.Errorf("d with its clock ahead: %+v", x)
	}
	pp.wait(10 * time.Minute)
	if x := agents()["d"]; x.Status != "lost" {
		t.Errorf("d with its clock ahead, after its boot_timeout: %+v", x)
	}
}
