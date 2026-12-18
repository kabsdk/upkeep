package link

import (
	"bytes"
	"errors"
	"io"
	"reflect"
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

// Random bytes never make the reader give a message that isn't whole, or panic.
func FuzzReader(f *testing.F) {
	f.Add([]byte(`{"state":{"up":true}}` + "\n"))
	f.Add([]byte(`{"lease":{"to":"b","body":"e30=","cert":"AQI=","sig":"Aw=="}}` + "\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		r := NewReader(bytes.NewReader(in), 1<<10, KindLease|KindState)
		for {
			m, err := r.Read()
			if err != nil {
				return
			}
			if k := m.kind(); k != KindLease && k != KindState {
				t.Fatalf("a message of kind %d", k)
			}
			if m.Lease != nil && (m.Lease.To == "" || m.Lease.TooLong()) {
				t.Fatalf("%+v", m.Lease)
			}
		}
	})
}
