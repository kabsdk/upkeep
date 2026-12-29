package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/jobs"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// What the agent keeps for the Upkeep server in each run's folder: the run's events and output, one JSON line each, and the
// number of the last one that the server has stored.
const (
	outboxFile = "server.jsonl"
	ackedFile  = "server.acked"
)

// How much is sent at once, how much may wait for the server's acknowledgement, and how long the agent waits for it before
// it sends the same again.
const (
	batchMsgs  = 256
	batchBytes = 192 << 10
	window     = 1024
	ackWithin  = 30 * time.Second
)

// outbox keeps what the Upkeep server is to hear of each run, in the run's folder, and sends it while upkeep-connect is
// connected, from the first message that the server has not acknowledged. So nothing is lost while the server is down or
// the machine reboots, and the server may get a message twice. It is a jobs.Watcher.
type outbox struct {
	dir   string // where the runs' folders are
	limit int64  // runs.max_output: the most output of one run that is sent
	hash  string // the agent's config: its fileHash
	log   *slog.Logger
	send  func(link.Msg) bool                          // to upkeep-connect: false if it is not connected, or does not take it now
	end   func(runner.RunID) (v jobs.Event, over bool) // jobs.Engine's EndOf
	now   func() time.Time
	kick  chan struct{}

	mu      sync.Mutex
	boxes   map[string]*box    // by the run's name, such as patch-15
	gone    map[string]goneRun // runs whose end the server waits for, and the agent has none to send
	reopens int                // how many runs the server asked for again since then, after it had had all of them
	rewinds int                // and how often it took back an acknowledgement of one that it did not have all of yet
	since   time.Time
}

// reopensAnHour is how many runs the agent sends again in an hour that the server had all of, and how often it goes back in one
// that it is still sending: each is read from the disk, and a server that somebody broke into could ask for them without end.
const reopensAnHour = 20

// resultLost is the end of a run that nobody can know any more.
const (
	resultLost = "lost"
	noEnd      = "its end is not known: the agent has lost what it kept of this run"
)

// goneRun is a run that the agent has nothing of: how much the server has of it, and when it was last told that the run is lost.
type goneRun struct {
	upto uint64
	told time.Time
}

// box is one run's messages for the server.
type box struct {
	run      string
	began    int64  // when the first message in the file is from
	config   string // the hash of the config that the run began with, or empty: a run that another agent process began, and could not write it down
	noted    bool   // the file has that, or began without it
	n        uint64 // messages in the file
	acked    uint64 // up to which the server has them
	ackedAt  int64  // where the message after acked begins in the file
	sent     uint64 // up to which they were sent since the connection or the last acknowledgement
	sentAt   int64
	waiting  time.Time // since when the server has had messages that it has not acknowledged
	size     int64     // of the file
	output   int64     // bytes of output in the file, as JSON
	cut      cut       // the lines of output that are not in it, as they were over the limit
	step     string    // the last event's: the output after it is that step's
	lost     int       // messages that could not be written to it since the last that could
	next     map[int]int64
	ended    bool
	end      []byte // the run's end, which could not be written yet, and its time
	endAt    int64
	marks    []mark // where each batch that was sent ends
	reopened bool   // the server had all of it once, and is sent it again (see reopen)
	broken   bool   // its file cannot be read: the server gets nothing more of the run
	failing  bool   // the last read for the server failed, which was logged
}

type mark struct {
	upto uint64
	at   int64
}

// entry is one line of the file: a message, and for a line of output where its command's next line begins, which only
// the agent needs, to know a line that it is given again after a restart.
type entry struct {
	link.RunMsg
	Next   int64  `json:"next,omitempty"`
	Cut    *cut   `json:"cut,omitempty"`    // what was cut before this message
	Config string `json:"config,omitempty"` // the box's: with the first event that could be written
}

// cut is how many lines of a run's output were not kept for the server, and where the command that had the last of them goes on.
type cut struct {
	Lines   int   `json:"lines"`
	Command int   `json:"command,omitempty"`
	Next    int64 `json:"next,omitempty"`
	Said    bool  `json:"said,omitempty"` // that output is missing, in the step that goes on
}

func newOutbox(dir string, cfg *agentconfig.Config, log *slog.Logger, send func(link.Msg) bool) *outbox {
	return &outbox{dir: dir, limit: cfg.Runs.MaxOutput.Bytes, hash: fileHash(cfg), log: log, send: send, now: time.Now, kick: make(chan struct{}, 1),
		end:   func(runner.RunID) (jobs.Event, bool) { return jobs.Event{}, true },
		boxes: map[string]*box{}, gone: map[string]goneRun{}}
}

func (o *outbox) file(run string) string { return filepath.Join(o.dir, run, outboxFile) }

// load finds the runs whose messages the server does not have all of yet, as the agent left them when it stopped, and those
// without an end.
func (o *outbox) load() {
	dirs, err := os.ReadDir(o.dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			o.log.Warn("cannot read the runs' folders for what the Upkeep server is to get", "error", err)
		}
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, d := range dirs {
		if _, err := os.Stat(o.file(d.Name())); err != nil {
			continue
		}
		if b := o.open(d.Name()); b.ended && b.acked >= b.n {
			delete(o.boxes, b.run)
		}
	}
	o.poke()
}

// finish writes the end of each run that has ended without one, as the agent stopped between the two. It comes after load, once
// the engine knows which run goes on.
func (o *outbox) finish() {
	o.mu.Lock()
	var runs []string
	for run, b := range o.boxes {
		if !b.ended && !b.broken {
			runs = append(runs, run)
		}
	}
	o.mu.Unlock()
	for _, run := range runs {
		id, ok := runner.ParseRunID(run)
		if !ok {
			continue
		}
		v, over := o.end(id)
		o.mu.Lock()
		b := o.boxes[run]
		done := b == nil || b.ended || b.broken // the run that went on has ended meanwhile
		o.mu.Unlock()
		if !over || done {
			continue
		}
		if v.Result == "" {
			v = jobs.Event{Run: id, At: o.now(), Bad: true, Result: resultLost, Text: noEnd}
		}
		o.Event(v)
	}
}

// open is a run's box, read from its file if there is one, or a broken one if it cannot be read.
func (o *outbox) open(run string) *box {
	if b := o.boxes[run]; b != nil {
		return b
	}
	b := &box{run: run, next: map[int]int64{}}
	if err := o.read(b); err != nil {
		o.log.Warn(fmt.Sprintf("cannot read what the Upkeep server is to get of %s; it gets nothing more of it", run),
			"run", run, "error", err)
		b = &box{run: run, broken: true}
	}
	o.boxes[run] = b
	return b
}

// read counts a box's messages in its file, and cuts off half a line at its end, which a crash left there.
func (o *outbox) read(b *box) error {
	f, err := os.OpenFile(o.file(b.run), os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if data, err := os.ReadFile(filepath.Join(o.dir, b.run, ackedFile)); err == nil {
		b.acked, _ = strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	}
	r := bufio.NewReader(f)
	var at int64
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(line) > 0 {
				if err := f.Truncate(at); err != nil {
					return err
				}
			}
			break
		}
		if err != nil {
			return err
		}
		var e entry
		if err := json.Unmarshal(line, &e); err != nil {
			return fmt.Errorf("line %d: %w", b.n+1, err)
		}
		if b.n++; b.n == 1 {
			b.began = e.At
		}
		at += int64(len(line))
		if b.n == b.acked {
			b.ackedAt = at
		}
		if e.Command > 0 {
			b.next[e.Command] = e.Next
			b.output += int64(len(line))
		} else {
			b.step = e.Step
		}
		if e.Config != "" {
			b.config, b.noted = e.Config, true
		}
		if e.Cut != nil {
			b.cut = *e.Cut
			b.next[b.cut.Command] = max(b.next[b.cut.Command], b.cut.Next)
		}
		b.ended = b.ended || e.Result != ""
	}
	if b.acked > b.n {
		b.acked, b.ackedAt = b.n, at
	}
	b.size, b.sent, b.sentAt = at, b.acked, b.ackedAt
	return nil
}

// add writes a message at the end of a run's file. The run waits for it, so it only appends. One that cannot be
// written, as on a full disk, is lost, and the next that can says how many were.
func (o *outbox) add(b *box, e entry) bool {
	line, err := json.Marshal(e)
	if err != nil {
		return false
	}
	return o.addLine(b, line, e.At)
}

// addLine adds a line, and says whether it could.
func (o *outbox) addLine(b *box, line []byte, at int64) bool {
	if err := o.put(b, line, at); err != nil {
		if b.lost == 0 {
			o.log.Warn(fmt.Sprintf("cannot keep a message of %s for the Upkeep server; it hears how many were lost once one "+
				"can be kept again", b.run), "run", b.run, "error", err)
		}
		b.lost++
		return false
	}
	return true
}

// put writes how many messages were lost, if any were, and the line.
func (o *outbox) put(b *box, line []byte, at int64) error {
	if b.n == 0 {
		b.began = at
	}
	if b.lost > 0 {
		note, _ := json.Marshal(entry{RunMsg: link.RunMsg{At: at, Bad: true, Text: fmt.Sprintf("%d of the run's messages "+
			"for the Upkeep server were lost, as the agent could not keep them; the agent's journal says why", b.lost)}})
		if err := o.write(b, note); err != nil {
			return err
		}
		b.n, b.lost = b.n+1, 0
	}
	if err := o.write(b, line); err != nil {
		return err
	}
	b.n++
	return nil
}

// write appends a line to a box's file, or nothing: half a line would spoil the rest.
func (o *outbox) write(b *box, line []byte) error {
	f, err := os.OpenFile(o.file(b.run), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return errors.Join(err, f.Truncate(b.size), f.Close())
	}
	b.size += int64(len(line)) + 1
	f.Close() // a write that the disk did not take shows when the batch is synced, before it is sent
	return nil
}

// waiting is how many runs have something for the server to get.
func (o *outbox) waiting() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.boxes)
}

func (o *outbox) poke() {
	select {
	case o.kick <- struct{}{}:
	default:
	}
}

// Event and Output make the outbox a jobs.Watcher.
func (o *outbox) Event(v jobs.Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b := o.open(v.Run.String())
	if b.broken {
		return
	}
	if v.Result != "" && b.cut.Lines > 0 {
		o.add(b, entry{RunMsg: link.RunMsg{At: v.At.UnixMilli(), Text: fmt.Sprintf("%d lines of output were not sent to "+
			"the Upkeep server, as they were over runs.max_output; the run's folder on the machine keeps what it can of them", b.cut.Lines)}, Cut: &cut{}})
		b.cut = cut{}
	}
	if v.Step != b.step {
		b.step, b.cut.Said = v.Step, false
	}
	msg := link.RunMsg{At: v.At.UnixMilli(), Step: v.Step, Text: v.Text, Bad: v.Bad, Result: string(v.Result), By: v.By, Changed: v.Changed, Lease: v.Lease}
	for _, f := range v.Facts {
		msg.Facts = append(msg.Facts, link.Fact{Key: f.Key, Value: f.Value})
	}
	if v.Begins {
		b.config = o.hash
	}
	e := entry{RunMsg: msg}
	if !b.noted {
		e.Config = b.config
	}
	if b.cut.Lines > 0 { // for the agent alone: it may restart before the run ends
		e.Cut = &b.cut
	}
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	switch {
	case o.addLine(b, line, v.At.UnixMilli()):
		b.ended, b.noted = b.ended || v.Result != "", true
	case v.Result != "": // not lost: the run's end waits until it can be written
		b.lost--
		b.end, b.endAt = line, v.At.UnixMilli()
	}
	o.poke()
}

// ending writes the ends of runs that could not be written before.
func (o *outbox) ending() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, b := range o.boxes {
		if b.end != nil && o.put(b, b.end, b.endAt) == nil {
			b.end, b.ended = nil, true
			o.poke()
		}
	}
}

// overLimit is what the server gets in place of a step's first line that is over the limit, with the run's folder after it; how many there
// were comes with the run's end. The page looks for it: from there on it cannot tell whether two tries of a check wrote the same.
const overLimit = "from here on, output is missing: the run has more than runs.max_output of it. What the machine keeps of the rest is in "

func (o *outbox) Output(run runner.RunID, command int, l runner.Line) {
	o.mu.Lock()
	defer o.mu.Unlock()
	b := o.open(run.String())
	if b.broken || l.Next <= b.next[command] { // or given again, after a restart
		return
	}
	b.next[command] = l.Next
	line, err := json.Marshal(entry{RunMsg: link.RunMsg{At: l.At.UnixMilli(), Command: command, Text: l.Text}, Next: l.Next})
	if err != nil {
		return
	}
	if b.output+int64(len(line))+1 > o.limit { // as the file has it, so that the limit is what the disk keeps
		said := b.cut.Said
		b.cut = cut{b.cut.Lines + 1, command, l.Next, true}
		if !said {
			note, _ := json.Marshal(entry{RunMsg: link.RunMsg{At: l.At.UnixMilli(), Step: b.step, Text: overLimit + filepath.Join(o.dir, b.run)}, Cut: &b.cut})
			b.cut.Said = o.put(b, note, l.At.UnixMilli()) == nil // or with the next line that is missing
			o.poke()
		}
		return
	}
	b.output += int64(len(line)) + 1
	o.addLine(b, line, l.At.UnixMilli())
	o.poke()
}

// acknowledged takes what the server says that it has of a run. At a connection that may be another run of that name, from before
// the machine was rebuilt, so it acknowledges nothing: the server finds that out by the next message of this one.
func (o *outbox) acknowledged(a *link.Ack) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if a.Unended && o.boxes[a.Run] != nil {
		if _, err := os.Stat(filepath.Join(o.dir, a.Run)); errors.Is(err, fs.ErrNotExist) { // deleted as too old since
			delete(o.boxes, a.Run)
		}
	}
	switch b := o.boxes[a.Run]; {
	case a.Unended && (b == nil || b.broken):
		o.reopen(a.Run, a.Upto)
	case a.Unended && a.Upto < b.acked:
		o.rewind(b, a.Upto)
	case a.Unended:
	default:
		if g, ok := o.gone[a.Run]; ok && a.Upto > g.upto { // it has the end that lost sent
			delete(o.gone, a.Run)
		} else if ok && a.Upto < g.upto { // it has lost some since it asked
			o.gone[a.Run] = goneRun{upto: a.Upto}
			o.poke()
		}
		o.ack(a.Run, a.Upto)
	}
}

// ack notes that the server has a run's messages up to upto: all that it has, which only grows. The agent takes it up to
// the end of the last batch that it sent, or is about to send, within it, where it knows the next message's place in the file. Fewer than
// before means that the server lost what it had acknowledged, and the agent sends the rest again. o.mu is held.
func (o *outbox) ack(run string, upto uint64) {
	b := o.boxes[run]
	if b == nil || b.broken {
		return
	}
	if upto < b.acked {
		o.rewind(b, upto)
		return
	}
	i := -1
	for j, m := range b.marks { // in order
		if m.upto > min(upto, b.sent) {
			break
		}
		i = j
	}
	if i < 0 {
		return
	}
	m := b.marks[i]
	b.marks = b.marks[i+1:]
	upto = m.upto
	b.acked, b.ackedAt, b.waiting = upto, m.at, time.Time{}
	if b.acked < b.sent {
		b.waiting = o.now()
	}
	// One that is sent again stays noted as it was: a write would make its folder new, and runs.keep goes by that. If the
	// agent stops before the server has all of it, the server asks again.
	if !b.reopened {
		if err := durable.WriteFile(filepath.Join(o.dir, run, ackedFile), []byte(strconv.FormatUint(upto, 10)+"\n")); err != nil {
			o.log.Warn("cannot note what the Upkeep server has of a run; it may get it again", "run", run, "error", err)
		}
	}
	if b.ended && b.acked == b.n {
		delete(o.boxes, run)
	}
	o.poke()
}

// reopen sends a run again that the server had all of. At a connection the server says what it has of each run that it knows no
// end of: after it was put back from a copy, that is one that has ended since. It gets the run from its first message, which
// tells it from another one of that name. If the agent has no end of it, as it goes on, was deleted, or the machine was rebuilt, see lost.
// o.mu is held.
func (o *outbox) reopen(run string, upto uint64) {
	if _, ok := runner.ParseRunID(run); !ok { // or it could be any path
		return
	}
	if !o.may(&o.reopens) {
		return
	}
	b := o.open(run)
	if b.broken || b.n <= upto && !b.ended {
		if !b.broken {
			delete(o.boxes, run)
		}
		o.gone[run] = goneRun{upto: upto} // for flush, with no lock held: to send takes the connection's, which others hold as they wait for this one
		o.poke()
		return
	}
	o.log.Warn(fmt.Sprintf("the Upkeep server has %d of %s's messages, fewer than it had; sent again, all %d", upto, run, b.n), "run", run)
	b.reopened = true
	b.acked, b.ackedAt, b.sent, b.sentAt = 0, 0, 0, 0
	o.poke()
}

// may counts one more of what the server may ask for reopensAnHour times an hour, and says whether it may. o.mu is held.
func (o *outbox) may(count *int) bool {
	if o.now().Sub(o.since) >= time.Hour {
		o.since, o.reopens, o.rewinds = o.now(), 0, 0
	}
	if *count >= reopensAnHour {
		return false
	}
	*count++
	return true
}

// rewind takes the server at its word that it has only upto of a box's messages, and sends from there again. An honest server says
// so after it lost some, as in a crash. Past the allowance the box stays as it is, and the server says it again.
func (o *outbox) rewind(b *box, upto uint64) {
	if !o.may(&o.rewinds) {
		return
	}
	at, err := o.offset(b.run, upto)
	if err != nil {
		o.log.Warn(fmt.Sprintf("the Upkeep server has %d of %s's messages, and the agent cannot find where the rest begin", upto,
			b.run), "run", b.run, "error", err)
		return
	}
	o.log.Warn(fmt.Sprintf("the Upkeep server has only %d of %s's messages, fewer than it said; sent again from there", upto,
		b.run), "run", b.run, "had", b.acked)
	b.acked, b.ackedAt = upto, at
	b.sent, b.sentAt, b.marks, b.waiting = b.acked, b.ackedAt, nil, time.Time{}
	if !b.reopened { // see ack
		if err := durable.WriteFile(filepath.Join(o.dir, b.run, ackedFile), []byte(strconv.FormatUint(upto, 10)+"\n")); err != nil {
			o.log.Warn("cannot note what the Upkeep server has of a run", "run", b.run, "error", err)
		}
	}
	o.poke()
}

// offset is where message n+1 of a run's file begins.
func (o *outbox) offset(run string, n uint64) (int64, error) {
	f, err := os.Open(o.file(run))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var at int64
	for range n {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return 0, err
		}
		at += int64(len(line))
	}
	return at, nil
}

// again sends whatever the server has not acknowledged again: after a new connection, or when it did not acknowledge in time.
func (o *outbox) again() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, b := range o.boxes {
		b.sent, b.sentAt, b.marks, b.waiting = b.acked, b.ackedAt, nil, time.Time{}
	}
	o.poke()
}

// run sends what there is to send, until ctx ends.
func (o *outbox) run(ctx context.Context) {
	t := time.NewTicker(ackWithin / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-o.kick:
		case <-t.C:
			o.ending()
			o.mu.Lock()
			late := false
			for _, b := range o.boxes {
				late = late || !b.waiting.IsZero() && o.now().Sub(b.waiting) > ackWithin
			}
			o.mu.Unlock()
			if late {
				o.again()
			}
		}
		o.flush()
	}
}

// flush sends what it can: of each run in turn, up to window messages that the server has not acknowledged.
func (o *outbox) flush() {
	o.mu.Lock()
	gone, runs := maps.Clone(o.gone), slices.Sorted(maps.Keys(o.boxes))
	o.mu.Unlock()
	for run, g := range gone {
		if !g.told.IsZero() && o.now().Sub(g.told) < ackWithin {
			continue
		}
		if !o.lost(run, g) {
			return
		}
	}
	for _, run := range runs {
		for {
			o.mu.Lock()
			b := o.boxes[run]
			if b == nil || b.broken || b.sent >= b.n || b.sent-b.acked >= window {
				o.mu.Unlock()
				break
			}
			began, config, first, from, most := b.began, b.config, b.sent+1, b.sentAt, min(batchMsgs, window-(b.sent-b.acked), b.n-b.sent)
			o.mu.Unlock()
			msgs, end, err := o.batch(run, from, int(most))
			o.mu.Lock()
			if err != nil && !b.failing {
				o.log.Warn(fmt.Sprintf("cannot read what the Upkeep server is to get of %s; the agent tries again", run), "run", run,
					"error", err)
			}
			b.failing = err != nil
			if err != nil || len(msgs) == 0 {
				o.mu.Unlock()
				break
			}
			if b.sent != first-1 || b.sentAt != from { // it was started again meanwhile
				o.mu.Unlock()
				continue
			}
			upto := first - 1 + uint64(len(msgs))
			b.sent, b.sentAt = upto, end // before it is sent, as ack takes only what is marked, and the server may answer at once
			b.marks = append(b.marks, mark{upto, end})
			if b.waiting.IsZero() {
				b.waiting = o.now()
			}
			o.mu.Unlock()
			if !o.send(link.Msg{Runs: &link.Runs{Run: run, Began: began, Config: config, First: first, Msgs: msgs}}) {
				o.mu.Lock()
				if n := len(b.marks); n > 0 { // still noted, as the last: not started again meanwhile, nor acknowledged, as a copy from before can be
					b.sent, b.sentAt, b.marks = first-1, from, b.marks[:n-1]
					if b.acked == b.sent {
						b.waiting = time.Time{}
					}
				}
				o.mu.Unlock()
				return // not connected, or upkeep-connect is busy: later
			}
		}
	}
}

// lost tells the server that nobody can know how a run ended that it waits for, unless the run goes on. Without that the server
// would wait for ever, and so would a schedule. It is told again until it says that it has it. lost says whether the connection took it.
func (o *outbox) lost(run string, g goneRun) bool {
	id, _ := runner.ParseRunID(run)
	_, over := o.end(id)
	o.mu.Lock()
	b := o.boxes[run]
	broken := b != nil && b.broken
	if !over || b != nil && !broken {
		if over || !broken { // one that goes on with a file that cannot be read is lost later: its end will not be in there
			delete(o.gone, run)
		}
		o.mu.Unlock()
		return true
	}
	o.mu.Unlock()
	if !o.send(link.Msg{Runs: &link.Runs{Run: run, First: g.upto + 1, Msgs: []link.RunMsg{{At: o.now().UnixMilli(), Bad: true, Result: resultLost,
		Text: noEnd}}}}) {
		return false
	}
	if g.told.IsZero() {
		o.log.Warn(fmt.Sprintf("the Upkeep server asked how %s ended, and the agent has lost what it kept of it", run), "run", run)
	}
	o.mu.Lock()
	if is, ok := o.gone[run]; ok && is.upto == g.upto { // it may have answered already
		o.gone[run] = goneRun{g.upto, o.now()}
	}
	o.mu.Unlock()
	return true
}

// batch reads up to most messages of a run from offset from on, and says where the next begins.
func (o *outbox) batch(run string, from int64, most int) ([]link.RunMsg, int64, error) {
	f, err := os.Open(o.file(run))
	if err != nil {
		return nil, from, err
	}
	defer f.Close()
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil, from, err
	}
	r := bufio.NewReader(f)
	var msgs []link.RunMsg
	at, size := from, 0
	for len(msgs) < most && size < batchBytes {
		line, err := r.ReadBytes('\n')
		if err != nil { // the end, or half a line that is still being written
			break
		}
		var e entry
		if err := json.Unmarshal(bytes.TrimSuffix(line, []byte("\n")), &e); err != nil {
			return nil, from, err
		}
		msgs = append(msgs, e.RunMsg)
		at += int64(len(line))
		size += len(line)
	}
	if len(msgs) > 0 { // what the server acknowledges must be on the disk here
		if err := f.Sync(); err != nil {
			return nil, from, err
		}
	}
	return msgs, at, nil
}
