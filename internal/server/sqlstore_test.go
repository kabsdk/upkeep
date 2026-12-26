package server

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
	"google.golang.org/protobuf/proto"
)

func event(at int64, text, result string) *upkeepv1.RunMsg {
	return &upkeepv1.RunMsg{AtUnixMs: at, Msg: &upkeepv1.RunMsg_Event{Event: &upkeepv1.RunEvent{Text: text, Result: result}}}
}

func line(at int64, command int32, text string) *upkeepv1.RunMsg {
	return &upkeepv1.RunMsg{AtUnixMs: at, Msg: &upkeepv1.RunMsg_Line{Line: &upkeepv1.OutputLine{Command: command, Text: text}}}
}

// The store keeps each message once, in order, also when the agent sends some again, and nothing after a gap. It keeps
// them when the server restarts.
func TestSQLStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), DBFile)
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	all := []*upkeepv1.RunMsg{event(1, "started", ""), line(2, 1, "Installing"), line(3, 1, "Complete! ünïcode"),
		event(4, "patch #1 succeeded", "succeeded")}
	add := func(first uint64, msgs []*upkeepv1.RunMsg, want uint64) {
		t.Helper()
		got, err := st.Add("a.example.com", "patch-1", first, msgs, "")
		if err != nil || got != want {
			t.Fatalf("Add(%d, %d messages) = %d, %v; want %d", first, len(msgs), got, err, want)
		}
	}
	add(1, all[:2], 2)
	add(4, all[3:], 2) // a gap: nothing
	add(1, all[:3], 3) // sent again from the start, after a lost acknowledgement
	st.Close()

	if st, err = OpenStore(path); err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	add(4, all[3:], 4)
	var got []Numbered
	for from := uint64(1); ; { // in pages of 3
		page, err := st.Messages("a.example.com", "patch-1", from, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		got, from = append(got, page...), page[len(page)-1].N+1
	}
	if len(got) != len(all) {
		t.Fatalf("%d messages, want %d", len(got), len(all))
	}
	for i := range all {
		if got[i].N != uint64(i+1) || !proto.Equal(got[i].Msg, all[i]) {
			t.Errorf("message %d = %d %v, want %v", i+1, got[i].N, got[i].Msg, all[i])
		}
	}
	if r, found, err := st.Run("a.example.com", "patch-1"); err != nil || !found || r.Result != "succeeded" || r.Started != 1 {
		t.Errorf("Run = %+v, %v, %v", r, found, err)
	}
	if _, found, err := st.Run("a.example.com", "patch-2"); err != nil || found {
		t.Errorf("Run(patch-2) = %v, %v", found, err)
	}

	// Past the most messages of a run, only a note where the first is missing, and the run's end.
	defer func(n uint64) { maxRunMsgs = n }(maxRunMsgs)
	maxRunMsgs = 2
	long := []*upkeepv1.RunMsg{event(1, "started", ""), line(2, 1, "a"), line(3, 1, "b"), line(4, 1, "c"),
		event(5, "patch #2 failed", "failed")}
	if n, err := st.Add("a.example.com", "patch-2", 1, long, ""); err != nil || n != 5 {
		t.Fatalf("Add = %d, %v", n, err)
	}
	if got, err = st.Messages("a.example.com", "patch-2", 1, 10); err != nil || len(got) != 4 || got[3].N != 5 ||
		got[2].Msg.GetEvent().GetText() != "the Upkeep server keeps 2 messages of a run; of the rest, only its end" {
		t.Errorf("Messages = %v, %v", got, err)
	}
	var result string
	var ended int64
	if err := st.db.QueryRow(`SELECT result, ended FROM runs WHERE run = 'patch-1'`).Scan(&result, &ended); err != nil || result != "succeeded" || ended != 4 {
		t.Errorf("run: %q, %d, %v", result, ended, err)
	}
	if _, err := st.db.Exec(`UPDATE meta SET value = '9' WHERE key = 'format'`); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(path); err == nil {
		t.Error("a database of another format was opened")
	}
}

// The last run of each job is its latest that has ended, in the database as in memory: a run's job is its name without
// the number, also when the name has digits of its own.
func TestLastRuns(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, s := range []Store{st, NewMemoryStore()} {
		for _, r := range []struct {
			agent, run string
			at         int64
			result     string
		}{
			{"a.example.com", "patch-1", 1, "failed"},
			{"a.example.com", "patch-2", 3, "succeeded"},
			{"a.example.com", "patch-3", 5, ""}, // running
			{"a.example.com", "find-updates-9", 2, "nothing to do"},
			{"a.example.com", "ipv6-check-10", 4, "deferred"},
			{"a.example.com", "ipv6-check-9", 1, "succeeded"},
			{"b.example.com", "patch-7", 9, "succeeded"},
		} {
			msgs := []*upkeepv1.RunMsg{event(r.at, "started", "")}
			if r.result != "" {
				msgs = append(msgs, event(r.at, "ended", r.result))
			}
			if _, err := s.Add(r.agent, r.run, 1, msgs, ""); err != nil {
				t.Fatal(err)
			}
		}
		last, err := s.LastRuns("a.example.com")
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range last {
			got[r.Run] = r.Result
		}
		if len(got) != 3 || got["patch-2"] != "succeeded" || got["find-updates-9"] != "nothing to do" || got["ipv6-check-10"] != "deferred" {
			t.Errorf("%T: %v", s, got)
		}
		// Only those that ended so.
		if last, err = s.LastRuns("a.example.com", "failed", "succeeded"); err != nil || len(last) != 2 {
			t.Errorf("%T, failed or succeeded: %v %v", s, last, err)
		}
		for _, r := range last {
			if r.Run != "patch-2" && r.Run != "ipv6-check-9" {
				t.Errorf("%T, failed or succeeded: %v", s, r)
			}
		}
	}
}

// What a run says that it ended as, and with, stays, whatever its agent sends later. Only blocked may follow, as the agent says that
// also of a run that had ended, when the machine does not know how its lease did.
func TestRunEndsOnce(t *testing.T) {
	for _, s := range bothStores(t) {
		for i, c := range [][3]string{{"failed", "succeeded", "failed"}, {"succeeded", "blocked", "blocked"}, {"blocked", "succeeded", "blocked"}} {
			run := fmt.Sprintf("patch-%d", i+1)
			first, again := event(2, "it was "+c[0], c[0]), event(4, "it was "+c[1], c[1])
			first.GetEvent().Facts = []*upkeepv1.Fact{{Key: "summary", Value: "true"}}
			first.GetEvent().Lease = "over"
			again.GetEvent().Facts = []*upkeepv1.Fact{{Key: "summary", Value: "changed"}, {Key: "more", Value: "x"}}
			again.GetEvent().Lease = "over"
			later := event(3, "", "")
			later.GetEvent().Step, later.GetEvent().Facts = "later", again.GetEvent().Facts
			for n, m := range []*upkeepv1.RunMsg{event(1, "started", ""), first, later, again} {
				if _, err := s.Add("a.example.com", run, uint64(n+1), []*upkeepv1.RunMsg{m}, ""); err != nil {
					t.Fatal(err)
				}
			}
			r, _, err := s.Run("a.example.com", run)
			r.Agent = "a.example.com"
			all := []RunInfo{r}
			if err := errors.Join(err, s.Detail(all)); err != nil {
				t.Fatal(err)
			}
			if r = all[0]; r.Result != c[2] || r.Text != "it was "+c[2] || r.Summary != "true" || r.LeaseOver != 2 || len(r.Steps) != 0 {
				t.Errorf("%T: %s and then %s: %+v", s, c[0], c[1], r)
			}
			if f, err := s.Facts("a.example.com", run); err != nil || len(f) != 1 {
				t.Errorf("%T: its facts: %+v, %v", s, f, err)
			}
		}
	}
}
