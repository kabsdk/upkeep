package link

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/sealed"
)

// A job request and an abort have limits for each of their parts, and no part for a command.
func TestRequestLimits(t *testing.T) {
	long := strings.Repeat("x", MaxReason+1)
	good := Request{Seq: 1, Job: "patch", BootID: "one", By: "kabs", Reason: "why"}
	read := func(m Msg) error {
		var b bytes.Buffer
		if err := Write(&b, m); err != nil {
			t.Fatal(err)
		}
		_, err := NewReader(&b, ToAgent, KindRequest|KindAbort|KindAck).Read()
		return err
	}
	if err := read(Msg{Request: &good}); err != nil {
		t.Fatal(err)
	}
	for what, change := range map[string]func(*Request){
		"no number": func(q *Request) { q.Seq = 0 }, "no job": func(q *Request) { q.Job = "" }, "a long job": func(q *Request) { q.Job = long[:MaxName+1] },
		"a long boot": func(q *Request) { q.BootID = long[:MaxName+1] }, "a long name": func(q *Request) { q.By = long[:MaxBy+1] },
		"a long reason": func(q *Request) { q.Reason = long },
	} {
		q := good
		if change(&q); read(Msg{Request: &q}) == nil {
			t.Errorf("%s is taken", what)
		}
	}
	for what, a := range map[string]Abort{"no run": {By: "kabs"}, "a long run": {Run: long[:MaxName+1]}, "a long name": {Run: "patch-1", By: long[:MaxBy+1]},
		"a long reason": {Run: "patch-1", Reason: long}} {
		if read(Msg{Abort: &a}) == nil {
			t.Errorf("an abort with %s is taken", what)
		}
	}
	for what, a := range map[string]Ack{"no run": {Upto: 1}, "a long run": {Run: long[:MaxName+1]}} {
		if read(Msg{Ack: &a}) == nil {
			t.Errorf("an acknowledgement with %s is taken", what)
		}
	}
	for _, line := range []string{`{"request":{"seq":1,"job":"patch","boot_id":"one","by":"kabs","reason":"","args":["x"]}}`,
		`{"request":{"seq":1,"job":"patch","boot_id":"one","by":"kabs","reason":"","env":{"A":"b"}}}`} {
		if _, err := NewReader(strings.NewReader(line+"\n"), ToAgent, KindRequest).Read(); err == nil {
			t.Errorf("%s is taken", line)
		}
	}
}

// What is signed is a hash and no more, and what comes back a signature or why there is none.
func TestSignLimits(t *testing.T) {
	read := func(m Msg, kind Kind) error {
		var b bytes.Buffer
		if err := Write(&b, m); err != nil {
			t.Fatal(err)
		}
		_, err := NewReader(&b, ToAgent, kind).Read()
		return err
	}
	for _, c := range []struct {
		name string
		m    Msg
		says string // or it is taken
	}{
		{"a hash", Msg{Sign: &Sign{Hash: make([]byte, MaxHash)}}, ""},
		{"a longer hash", Msg{Sign: &Sign{Hash: make([]byte, MaxHash+1)}}, "a handshake to sign with a hash that is too long"},
		{"a signature", Msg{Signed: &Signed{Hash: make([]byte, MaxHash), Sig: make([]byte, sealed.SigSize)}}, ""},
		{"why there is none", Msg{Signed: &Signed{Hash: make([]byte, 32), Why: strings.Repeat("x", MaxWhy)}}, ""},
		{"a longer signature", Msg{Signed: &Signed{Sig: make([]byte, sealed.SigSize+1)}}, "a signature with a part that is too long"},
		{"one of a longer hash", Msg{Signed: &Signed{Hash: make([]byte, MaxHash+1)}}, "a signature with a part that is too long"},
		{"a longer reason", Msg{Signed: &Signed{Why: strings.Repeat("x", MaxWhy+1)}}, "a signature with a part that is too long"},
	} {
		err := read(c.m, KindSign|KindSigned)
		if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", c.name, err)
		}
		if read(c.m, KindSettings) == nil {
			t.Errorf("%s: taken by the end that does not take it", c.name)
		}
	}
}
