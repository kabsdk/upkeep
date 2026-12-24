package link

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/sealed"
)

func TestLink(t *testing.T) {
	var b bytes.Buffer
	settings := Msg{Settings: &Settings{Name: "ldap01.example.com", Server: "patch01.example.com", Address: "patch01.example.com:8443",
		Cert: "-----BEGIN CERTIFICATE-----\n", Keepalive: 20 * time.Second}}
	sealed := Msg{Lease: &Lease{To: "ldap02.example.com", Message: sealed.Message{Body: []byte(`{"kind":"ask"}`), Cert: []byte{1, 2}, Sig: []byte{3}}}}
	state := Msg{State: &State{Why: "can't reach patch01.example.com:8443"}}
	for _, m := range []Msg{settings, sealed, state} {
		if err := Write(&b, m); err != nil {
			t.Fatal(err)
		}
	}
	r := NewReader(&b, ToConnect, KindSettings|KindLease|KindState)
	for _, want := range []Msg{settings, sealed, state} {
		if got, err := r.Read(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, %v", got, err)
		}
	}
	if _, err := r.Read(); !errors.Is(err, io.EOF) {
		t.Errorf("at the end: %v", err)
	}
	if err := Write(io.Discard, Msg{}); err == nil {
		t.Error("wrote a message of no kind")
	}
	if err := Write(io.Discard, Msg{State: &State{}, Lease: &Lease{}}); err == nil {
		t.Error("wrote a message of two kinds")
	}
}

// Whatever comes on the socket, the reader gives one message of a kind that it takes, or an error.
func TestLinkRefuses(t *testing.T) {
	long := `{"lease":{"to":"b","body":"` + strings.Repeat("A", 100<<10) + `"}}` + "\n"
	for _, c := range []struct {
		name, in string
		want     string
	}{
		{"no kind", "{}\n", "no message"},
		{"two kinds", `{"state":{"up":true},"lease":{"to":"b"}}` + "\n", "more than one"},
		{"a kind that this end doesn't take", `{"settings":{"name":"a"}}` + "\n", "doesn't take"},
		{"an unknown field", `{"state":{"up":true,"run":"rm -rf /"}}` + "\n", "can't be read"},
		{"an unknown kind", `{"command":["sh"]}` + "\n", "can't be read"},
		{"two on one line", `{"state":{"up":true}} {"state":{"up":true}}` + "\n", "more than one"},
		{"not JSON", "hello\n", "can't be read"},
		{"cut off", `{"state":{"up":true}}`, "unexpected EOF"},
		{"too long", long, "too long"},
		{"a lease message for nobody", `{"lease":{"body":"e30="}}` + "\n", "for nobody"},
		{"a lease message that is too long", `{"lease":{"to":"b","sig":"` + strings.Repeat("A", 400) + `"}}` + "\n", "too long"},
		{"a } too many", `{"state":{"up":true}}}` + "\n", "isn't written as this protocol writes it"},
		{"keys in capitals", `{"STATE":{"UP":true}}` + "\n", "isn't written as this protocol writes it"},
		{"a key twice", `{"state":{"up":false,"why":"a"},"state":{"up":true}}` + "\n", "isn't written as this protocol writes it"},
		{"an empty reason", `{"state":{"up":false,"why":""}}` + "\n", "isn't written as this protocol writes it"},
		{"spaces", `{"state": {"up":true}}` + "\n", "isn't written as this protocol writes it"},
		{"a long reason", `{"state":{"up":false,"why":"` + strings.Repeat("x", MaxWhy+1) + `"}}` + "\n", "longer than 2048 bytes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := NewReader(strings.NewReader(c.in), ToAgent/4, KindLease|KindState)
			if m, err := r.Read(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %+v, %v; want %q", m, err, c.want)
			}
		})
	}
}

// The agent's status reaches upkeep-connect whole, and one that is too long, or has one part too many, doesn't.
func TestLinkStatus(t *testing.T) {
	full := &Status{Reboot: &Reboot{Run: "patch-15", Step: "reboot", Since: 1}, Lease: &LeaseState{Run: "patch-15", Held: true, Since: 2},
		Rebooting: 3, Certificates: []CertUntil{{"connection", 4}, {"lease", 5}, {"ca", 6}}}
	for range MaxBlocked {
		full.Blocked = append(full.Blocked, Blocked{Run: "patch-14", Step: "post-check", Why: strings.Repeat("x", MaxStatusText), Since: 7})
	}
	full.MoreBlocked = 3
	for range MaxConfigJobs {
		full.Again = append(full.Again, Again{Job: strings.Repeat("j", MaxName), From: 8, Run: strings.Repeat("r", MaxName)})
	}
	full.NoLease = strings.Repeat("x", MaxStatusText)
	var b bytes.Buffer
	if err := Write(&b, Msg{Status: full}); err != nil {
		t.Fatal(err)
	}
	if got, err := NewReader(&b, ToConnect, KindStatus).Read(); err != nil || !reflect.DeepEqual(got.Status, full) {
		t.Errorf("got %+v, %v", got, err)
	}
	for _, c := range []struct {
		name   string
		change func(*Status)
	}{
		{"one blocked run too many", func(s *Status) { s.Blocked = append(s.Blocked, s.Blocked[0]) }},
		{"more, when not all are told", func(s *Status) { s.Blocked = s.Blocked[1:] }},
		{"fewer than none more", func(s *Status) { s.MoreBlocked = -1 }},
		{"a blocked run without a name", func(s *Status) { s.Blocked[3].Run = "" }},
		{"a long reason", func(s *Status) { s.Blocked[0].Why += "x" }},
		{"a long step of a blocked run", func(s *Status) { s.Blocked[0].Step = strings.Repeat("a", MaxName+1) }},
		{"a long run name", func(s *Status) { s.Blocked[0].Run = strings.Repeat("a", MaxName+1) }},
		{"a reboot without a run", func(s *Status) { s.Reboot.Run = "" }},
		{"a long step", func(s *Status) { s.Reboot.Step = strings.Repeat("a", MaxName+1) }},
		{"a lease without a run", func(s *Status) { s.Lease.Run = "" }},
		{"a long wait", func(s *Status) { s.Lease.Waits = strings.Repeat("x", MaxStatusText+1) }},
		{"a certificate of another use", func(s *Status) { s.Certificates[0].Use = "server" }},
		{"a certificate twice", func(s *Status) { s.Certificates[1].Use = "connection" }},
		{"a long reason for no lease", func(s *Status) { s.NoLease += "x" }},
		{"one job too many that may start again", func(s *Status) { s.Again = append(s.Again, s.Again[0]) }},
		{"a job that may start again without a name", func(s *Status) { s.Again[1].Job = "" }},
		{"a long name of a job that may start again", func(s *Status) { s.Again[1].Job += "j" }},
		{"a long name of a run that it counts from", func(s *Status) { s.Again[1].Run += "r" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := *full
			s.Blocked, s.Certificates, s.Again = slices.Clone(full.Blocked), slices.Clone(full.Certificates), slices.Clone(full.Again)
			r, l := *full.Reboot, *full.Lease
			s.Reboot, s.Lease = &r, &l
			c.change(&s)
			line, err := json.Marshal(Msg{Status: &s})
			if err != nil {
				t.Fatal(err)
			}
			if m, err := NewReader(bytes.NewReader(append(line, '\n')), ToConnect, KindStatus).Read(); err == nil ||
				!strings.Contains(err.Error(), "a status with") {
				t.Errorf("got %+v, %v", m, err)
			}
		})
	}
	if _, err := NewReader(strings.NewReader(`{"status":{}}`+"\n"), ToAgent, KindLease|KindState).Read(); err == nil {
		t.Error("the agent took a status")
	}
}

// Random bytes never make the reader give a message that isn't whole, or panic.
func FuzzReader(f *testing.F) {
	f.Add([]byte(`{"state":{"up":true}}` + "\n"))
	f.Add([]byte(`{"lease":{"to":"b","body":"e30=","cert":"AQI=","sig":"Aw=="}}` + "\n"))
	f.Add([]byte(`{"status":{"blocked":[{"run":"patch-2","why":"x","since":1}],"lease":{"run":"patch-2","held":true,"since":1},` +
		`"certificates":[{"use":"ca","until":2}]}}` + "\n"))
	f.Add([]byte(`{"request":{"seq":1,"job":"patch","boot_id":"b","by":"kabs","reason":"x"}}` + "\n"))
	f.Add([]byte(`{"abort":{"run":"patch-1","by":"kabs","reason":"x"}}` + "\n"))
	f.Add([]byte(`{"ack":{"run":"patch-1","upto":3,"unended":true}}` + "\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		r := NewReader(bytes.NewReader(in), 1<<12, KindLease|KindState|KindStatus|KindRequest|KindAbort|KindAck)
		for {
			m, err := r.Read()
			if err != nil {
				return
			}
			if k := m.kind(); k&(k-1) != 0 || k&(KindLease|KindState|KindStatus|KindRequest|KindAbort|KindAck) == 0 || m.Check() != nil {
				t.Fatalf("a message of kind %d", k)
			}
			if m.Lease != nil && (m.Lease.To == "" || m.Lease.TooLong()) {
				t.Fatalf("%+v", m.Lease)
			}
			if m.Status != nil && (len(m.Status.Blocked) > MaxBlocked || m.Status.Check() != nil) {
				t.Fatalf("%+v", m.Status)
			}
		}
	})
}
