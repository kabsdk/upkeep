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

// The kinds. After Ended and Refused comes nothing more.
const (
	Happened Kind = "event"   // Text is something that happened in the run
	Output   Kind = "output"  // Text is a line that a command wrote
	Ended    Kind = "ended"   // the run has ended with Result, or there was nothing to run; Text says how it went
	Refused  Kind = "refused" // nothing was done; Text says why
)

// Message is one line of the agent's answer on its local socket.
type Message struct {
	Kind   Kind        `json:"kind"`
	At     time.Time   `json:"at,omitzero"`
	Run    string      `json:"run,omitempty"` // as people say it, such as patch #15
	Text   string      `json:"text"`
	Result jobs.Result `json:"result,omitempty"`

	lost int // this many lines of output were left out here
}

// hub passes what happens in the runs on to whoever watches. A run never waits for them.
type hub struct {
	mu       sync.Mutex
	watchers []*watcher
}

// maxWaiting is how much output may wait for somebody whose terminal is slow, in bytes. What comes then is left out.
const maxWaiting = 1 << 20

// watcher is somebody who watches, with what they haven't got yet.
type watcher struct {
	hub     *hub
	more    chan struct{} // holds one: there is something in queue
	queue   []Message     // the hub's lock guards this and waiting
	waiting int           // bytes of output in queue
}

func (h *hub) watch() *watcher {
	w := &watcher{hub: h, more: make(chan struct{}, 1)}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.watchers = append(h.watchers, w)
	return w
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
	if w.waiting+len(m.Text) <= maxWaiting {
		w.waiting += len(m.Text)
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
	m := Message{Kind: Happened, At: v.At, Run: v.Run.Title(), Text: v.Text, Result: v.Result}
	if v.Result != "" {
		m.Kind = Ended
	}
	h.send(m)
}

func (h *hub) Output(run runner.RunID, _ int, l runner.Line) {
	h.send(Message{Kind: Output, At: l.At, Run: run.Title(), Text: l.Text})
}

// text is the message's, with what was left out.
func (m Message) text(run runner.RunID) string {
	if m.lost == 0 {
		return m.Text
	}
	return fmt.Sprintf("%d lines of output came too fast and are left out here: see %s", m.lost,
		filepath.Join(agentconfig.RunsDir, run.String()))
}
