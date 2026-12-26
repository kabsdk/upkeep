package agent

import (
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Kind says what a Message is about.
type Kind string

// The kinds. After Ended, Refused and State comes nothing more.
const (
	Happened Kind = "event"   // Text is something that happened in the run
	Output   Kind = "output"  // Text is a line that a command wrote
	Notice   Kind = "notice"  // Text is what whoever asks should know first
	Ended    Kind = "ended"   // the run has ended with Result; Text says how it went
	Refused  Kind = "refused" // nothing was done; Text says why
	State    Kind = "status"  // Status is what was asked for
)

// Message is one line of the agent's answer on its local socket.
type Message struct {
	Kind   Kind        `json:"kind"`
	At     time.Time   `json:"at,omitzero"`
	Run    string      `json:"run,omitempty"` // as people say it, such as patch #15
	Text   string      `json:"text"`
	Result jobs.Result `json:"result,omitempty"`
	Folder string      `json:"folder,omitempty"` // where the output is of a run that ended badly, or that still blocks the agent
	Status *Status     `json:"status,omitempty"`
	// The agent has asked for the machine's reboot, so this may be the last message before that.
	Reboots bool `json:"reboots,omitempty"`

	lost int // this many lines of output were left out here
}

// Status is what the agent does, and whether it has to be restarted.
type Status struct {
	jobs.Status
	// What has changed on the disk since the agent started, such as its config, and what to do to use it; empty if nothing
	// has. The agent goes on with what it had then.
	Changed string `json:"changed,omitempty"`
	// Server is how it is with the stream to the Upkeep server.
	Server *Connection `json:"server,omitempty"`
	// NoMetrics is why the agent cannot write its metrics; empty if it can.
	NoMetrics string `json:"no_metrics,omitempty"`
}

// hub passes what happens in the runs on to whoever watches. A run never waits for them.
type hub struct {
	mu       sync.Mutex
	watchers []*watcher
	last     []Message // of the last run, for somebody who comes later; without the oldest if there are too many
	size     int       // of last
	lost     int       // how many of its lines of output are not in last any more
	changed  func()    // after each event; set before the engine runs
}

// maxWaiting is how much may wait for somebody whose terminal is slow, and how much is kept of the last run, in bytes.
const maxWaiting = 4 << 20

// cost is what a message takes of that, more or less.
func (m Message) cost() int { return len(m.Text) + 200 }

// watcher is somebody who watches, with what they have not got yet.
type watcher struct {
	hub     *hub
	more    chan struct{} // holds one: there is something in queue
	queue   []Message     // the hub's lock guards this and waiting
	waiting int           // what the output in queue costs
}

// watch gives what happens from now on, after what has happened already in the last run if that is asked for.
func (h *hub) watch(already bool) *watcher {
	w := &watcher{hub: h, more: make(chan struct{}, 1)}
	h.mu.Lock()
	defer h.mu.Unlock()
	if already && len(h.last) > 0 {
		if h.lost > 0 {
			w.queue = append(w.queue, Message{Kind: Happened, At: h.last[0].At, Run: h.last[0].Run, lost: h.lost})
		}
		w.queue = append(w.queue, h.last...)
		w.more <- struct{}{}
	}
	h.watchers = append(h.watchers, w)
	return w
}

// keep keeps a message for somebody who comes later.
func (h *hub) keep(m Message) {
	if len(h.last) > 0 && h.last[0].Run != m.Run {
		h.last, h.size, h.lost = nil, 0, 0
	}
	h.last = append(h.last, m)
	h.size += m.cost()
	for h.size > maxWaiting {
		if h.last[0].Kind == Output {
			h.lost++
		}
		h.size -= h.last[0].cost()
		h.last = h.last[1:]
	}
}

func (w *watcher) close() {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	w.hub.watchers = slices.DeleteFunc(w.hub.watchers, func(o *watcher) bool { return o == w })
}

// take gives what has come since the last time.
func (w *watcher) take() []Message {
	w.hub.mu.Lock()
	defer w.hub.mu.Unlock()
	q := w.queue
	w.queue, w.waiting = nil, 0
	return q
}

func (h *hub) send(m Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.keep(m)
	for _, w := range h.watchers {
		w.add(m)
		select {
		case w.more <- struct{}{}:
		default:
		}
	}
}

func (w *watcher) add(m Message) {
	if m.Kind != Output {
		w.queue = append(w.queue, m)
		return
	}
	if w.waiting+m.cost() <= maxWaiting {
		w.waiting += m.cost()
		w.queue = append(w.queue, m)
		return
	}
	w.waiting = maxWaiting // until take: else shorter lines would still get in between
	if last := &w.queue[len(w.queue)-1]; last.lost > 0 {
		last.lost++
		return
	}
	w.queue = append(w.queue, Message{Kind: Happened, At: m.At, Run: m.Run, lost: 1})
}

// Event and Output make the hub a jobs.Watcher.
func (h *hub) Event(v jobs.Event) {
	m := Message{Kind: Happened, At: v.At, Run: v.Run.Title(), Text: v.Text, Result: v.Result, Reboots: v.Reboots}
	if v.Result != "" {
		m.Kind = Ended
	}
	if v.Result == jobs.Failed || v.Result == jobs.Blocked {
		from := v.Run
		if v.StillBlocks != nil {
			from = *v.StillBlocks
		}
		m.Folder = filepath.Join(agentconfig.RunsDir, from.String())
	}
	h.send(m)
	if h.changed != nil {
		h.changed()
	}
}

func (h *hub) Output(run runner.RunID, _ int, l runner.Line) {
	h.send(Message{Kind: Output, At: l.At, Run: run.Title(), Text: l.Text})
}

// text is the message's, with what was left out.
func (m Message) text(run runner.RunID) string {
	if m.lost == 0 {
		return m.Text
	}
	return fmt.Sprintf("%d lines of output are left out here: see %s", m.lost,
		filepath.Join(agentconfig.RunsDir, run.String()))
}
