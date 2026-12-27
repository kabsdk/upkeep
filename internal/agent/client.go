package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"time"
)

// ErrNoAnswer says that the agent could not be asked.
var ErrNoAnswer = errors.New("the agent does not answer")

// ErrCutOff says that the agent stopped answering before it was done. The run goes on when the agent is back.
var ErrCutOff = errors.New("the agent has stopped answering")

// answerTime is how long the agent may take to begin its answer. It reads or writes something on its disk first, which may
// be busy. The rest comes as the run goes on.
var answerTime = 30 * time.Second

// Ask asks the agent something on its local socket, and gives every message of its answer to each. It comes back after
// the last one, or when ctx ends: that ends the watching, and not the run.
func Ask(ctx context.Context, socket string, req Request, each func(Message)) error {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", socket)
	if err != nil {
		return errors.Join(ErrNoAnswer, err)
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if err := conn.SetDeadline(time.Now().Add(answerTime)); err != nil {
		return err
	}
	// If that fails, the agent may have said already why it does not want to hear it.
	asked := json.NewEncoder(conn).Encode(req)
	from := json.NewDecoder(bufio.NewReader(conn))
	for first := true; ; {
		var m Message
		if err := from.Decode(&m); err != nil {
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case first && (asked != nil || errors.Is(err, os.ErrDeadlineExceeded)):
				return errors.Join(ErrNoAnswer, asked, err)
			}
			return ErrCutOff
		}
		each(m)
		if first && m.Kind != Notice { // that one comes before the agent does anything
			first = false
			if err := conn.SetDeadline(time.Time{}); err != nil && ctx.Err() == nil {
				return err
			}
		}
		if m.Kind == Ended || m.Kind == Refused || m.Kind == State {
			return nil
		}
	}
}
