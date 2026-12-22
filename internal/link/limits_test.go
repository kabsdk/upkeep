package link

import (
	"bytes"
	"strings"
	"testing"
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
