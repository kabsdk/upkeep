package jobs

import (
	"errors"
	"fmt"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/runner"
)

// Answered is the last job request of the Upkeep server's that the agent answered, with its answer, in agent.json. It
// is written there before the run starts, in the same write, so that a request that is asked again, because its answer
// was lost or the agent restarted, gets the same answer and never starts twice.
type Answered struct {
	Seq     uint64        `json:"seq"`
	Job     string        `json:"job"`
	Run     *runner.RunID `json:"run,omitempty"`
	Refused string        `json:"refused,omitempty"`
	Started time.Time     `json:"started,omitzero"` // when the run began; zero if an older version of the agent wrote this
}

// Answer is what became of a request: its run, or why it was refused. Job is the job that the request with its number
// was for, and Last the number of the agent's last request after it. Started is when the run began, as its first event says.
type Answer struct {
	Job     string
	Run     runner.RunID
	Refused string
	Last    uint64
	Started time.Time
}

// LastRequest is the number of the last request the agent answered.
func (e *Engine) LastRequest() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastSeq()
}

func (e *Engine) lastSeq() uint64 {
	if e.agent.Request == nil {
		return 0
	}
	return e.agent.Request.Seq
}

// Requested answers the Upkeep server's request number seq to run job, for whoever by names, as StartRemote. The same
// number as the last one gets the same answer again, with the job it was for, which may be another. Any number but the next is refused and not written down, so that
// a hijacked server cannot use them up; so is a request from before the machine's last boot, which is written down.
func (e *Engine) Requested(seq uint64, bootID, job, by string) Answer {
	e.mu.Lock()
	defer e.mu.Unlock()
	last := e.lastSeq()
	if a := e.agent.Request; a != nil && seq == a.Seq {
		answer := Answer{Job: a.Job, Refused: a.Refused, Last: last}
		if a.Run != nil {
			answer.Run, answer.Started = *a.Run, a.Started
		}
		return answer
	}
	if seq != last+1 {
		return Answer{Job: job, Refused: fmt.Sprintf("request %d is not the next one: the agent's last was %d", seq, last), Last: last}
	}
	if by != "" {
		by = "the Upkeep server, for " + by
	}
	var err error
	var id runner.RunID
	if bootID != e.bootID {
		err = refused("it was asked for before the machine's last boot")
	} else {
		e.request = seq
		id, err = e.asking(func() (runner.RunID, error) {
			return e.start(job, by, func(j *agentconfig.Job) error { return e.remote(job, j) }, false, func() bool { return true })
		})
		e.request = 0
	}
	if err == nil {
		return Answer{Job: job, Run: id, Last: seq, Started: e.agent.Request.Started}
	}
	e.log.Warn("not started", "job", job, "by", by, "request", seq, "error", err)
	var r Refused
	if !errors.As(err, &r) { // such as a disk that fails: asking again may do
		return Answer{Job: job, Refused: err.Error(), Last: last}
	}
	if werr := e.change(func(a *agentState) { a.Request = &Answered{Seq: seq, Job: job, Refused: r.Why} }); werr != nil {
		return Answer{Job: job, Refused: r.Why, Last: last}
	}
	return Answer{Job: job, Refused: r.Why, Last: seq}
}
