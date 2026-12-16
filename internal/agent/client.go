package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"time"
)

// ErrNoAnswer says that the agent couldn't be asked.
var ErrNoAnswer = errors.New("the agent doesn't answer")

// ErrCutOff says that the agent stopped answering before it was done. The run goes on when the agent is back.
var ErrCutOff = errors.New("the agent has stopped answering")

// statusTime is how long the agent may take to say what it is doing. It reads that from its disk, which may be busy. Any
// other answer comes as the run goes on.
var statusTime = 30 * time.Second

// Ask asks the agent something on its local socket, and gives every message of its answer to each. It comes back after
// the last one, or when ctx ends: that ends the watching, and not the run.
func Ask(ctx context.Context, socket string, req Request, each func(Message)) error {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", socket)
	if err != nil {
		return errors.Join(ErrNoAnswer, err)
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if req.Do == DoStatus {
		if err := conn.SetDeadline(time.Now().Add(statusTime)); err != nil {
			return err
		}
	}
	// If that fails, the agent may have said already why it doesn't want to hear it.
	asked := json.NewEncoder(conn).Encode(req)
	from := json.NewDecoder(bufio.NewReader(conn))
	for first := true; ; first = false {
		var m Message
		if err := from.Decode(&m); err != nil {
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case first:
				return errors.Join(ErrNoAnswer, asked, err)
			}
			return ErrCutOff
		}
		each(m)
		if m.Kind == Ended || m.Kind == Refused || m.Kind == State {
			return nil
		}
	}
}
