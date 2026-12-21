package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/kabsdk/upkeep/internal/link"
)

// The schedules on the people port (decision 44):
//
//	GET  /api/v1/schedules                           the schedules document, what goes on with each, and warnings
//	PUT  /api/v1/schedules                           a new document: {"revision": N, "schedules": [...], "reason": "..."}
//	GET  /api/v1/schedules/changes                   who changed the schedules, when, why and what, the latest first
//	GET  /api/v1/schedules/{name}/runs               a schedule's runs, the latest first, with each agent's turn
//	GET  /api/v1/schedules/{name}/runs/{n}           one of them, and beside it the agents' runs, with their steps
//	POST /api/v1/schedules/{name}/run                start a run now: {"reason": "..."}
//	POST /api/v1/schedules/{name}/runs/{n}/stop      stop a run: the agents that run finish, and no other starts; again,
//	                                                 stop waiting for them, each lost
//	POST /api/v1/schedules/{name}/pause              pause it: {"reason": "..."}
//	POST /api/v1/schedules/{name}/resume             end its pause
//	POST /api/v1/schedules/{name}/resume-anyway      end its block, without the job's success
//	GET  /api/v1/agents/{agent}/config               what the agent last said of its config
//
// Changing them takes an operator's token, as starting a job does: a schedule only says when.

// The longest document that the API reads, and how many changes and runs it gives at most.
const (
	apiDocument  = 1 << 20
	changesLimit = 200
	schedRuns    = 100
)

func (s *Server) handleSchedules(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/schedules", s.allow("viewer", s.apiSchedules))
	mux.HandleFunc("PUT /api/v1/schedules", s.allow("operator", s.apiPutSchedules))
	mux.HandleFunc("GET /api/v1/schedules/changes", s.allow("viewer", s.apiChanges))
	mux.HandleFunc("GET /api/v1/schedules/{name}/runs", s.allow("viewer", s.apiSchedRuns))
	mux.HandleFunc("GET /api/v1/schedules/{name}/runs/{n}", s.allow("viewer", s.apiSchedRun))
	mux.HandleFunc("POST /api/v1/schedules/{name}/run", s.allow("operator", s.apiRunNow))
	mux.HandleFunc("POST /api/v1/schedules/{name}/runs/{n}/stop", s.allow("operator", s.apiStop))
	mux.HandleFunc("POST /api/v1/schedules/{name}/pause", s.allow("operator", s.apiPause(true)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/resume", s.allow("operator", s.apiPause(false)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/resume-anyway", s.allow("operator", s.apiResumeAnyway))
	mux.HandleFunc("GET /api/v1/agents/{agent}/config", s.allow("viewer", s.apiConfig))
}

func (s *Server) apiSchedules(w http.ResponseWriter, _ *http.Request, _ caller) {
	doc, status := s.sched.status()
	for i := range status {
		r, err := s.store.LastSchedRun(status[i].Name)
		if err != nil {
			fail(w, http.StatusInternalServerError, "the schedules' runs can't be read: "+err.Error())
			return
		}
		if r != nil {
			status[i].Last = &LastSchedRun{N: r.N, Ended: r.Ended, Result: r.Result, Summary: r.Summary}
		}
	}
	reply(w, http.StatusOK, map[string]any{"revision": doc.Revision, "time_zone": s.zone, "schedules": doc.Schedules,
		"status": status, "warnings": s.sched.warnings()})
}

func (s *Server) apiPutSchedules(w http.ResponseWriter, r *http.Request, who caller) {
	var body struct {
		Revision  *int64     `json:"revision"`
		Schedules []Schedule `json:"schedules"`
		Reason    string     `json:"reason"`
	}
	d := json.NewDecoder(io.LimitReader(r.Body, apiDocument))
	d.DisallowUnknownFields()
	err := d.Decode(&body)
	if err == nil && d.Decode(&struct{}{}) != io.EOF {
		err = errors.New("there is more after it")
	}
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Sprintf("the body isn't {\"revision\": N, \"schedules\": [...], \"reason\": \"...\"} of at most %d bytes: %v",
			apiDocument, err))
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	switch {
	case body.Revision == nil:
		fail(w, http.StatusBadRequest, "a change names the revision that it was made from, as GET /api/v1/schedules gives it")
		return
	case body.Schedules == nil:
		fail(w, http.StatusBadRequest, "a change has the schedules, all of them: [] for none")
		return
	case body.Reason == "" || len(body.Reason) > link.MaxReason:
		fail(w, http.StatusBadRequest, fmt.Sprintf("every action needs a reason, for the audit log, of at most %d bytes", link.MaxReason))
		return
	}
	doc, what, problems, err := s.sched.put(*body.Revision, body.Schedules, who.name, body.Reason)
	switch {
	case errors.Is(err, errConflict):
		reply(w, http.StatusConflict, map[string]any{"error": strings.TrimPrefix(err.Error(), errConflict.Error()+": "),
			"revision": doc.Revision})
	case errors.Is(err, errNotStarted):
		fail(w, http.StatusServiceUnavailable, err.Error())
	case err != nil:
		fail(w, http.StatusInternalServerError, err.Error())
	case len(problems) > 0:
		reply(w, http.StatusBadRequest, map[string]any{"error": "the schedules weren't changed: " + strings.Join(problems, "; "),
			"problems": problems})
	default:
		if what == nil {
			what = []string{}
		}
		reply(w, http.StatusOK, map[string]any{"revision": doc.Revision, "what": what, "warnings": s.sched.warnings()})
	}
}

func (s *Server) apiChanges(w http.ResponseWriter, _ *http.Request, _ caller) {
	all, err := s.store.Changes(changesLimit)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the changes can't be read: "+err.Error())
		return
	}
	reply(w, http.StatusOK, map[string]any{"time_zone": s.zone, "changes": all})
}

func (s *Server) apiSchedRuns(w http.ResponseWriter, r *http.Request, _ caller) {
	name := r.PathValue("name")
	if !scheduleName.MatchString(name) {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s isn't a schedule's name", short(name)))
		return
	}
	runs, err := s.store.SchedRuns(name, schedRuns)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the runs can't be read: "+err.Error())
		return
	}
	s.sched.mu.Lock() // a run that goes on, as it is now
	if g := s.sched.going[name]; g != nil && len(runs) > 0 && runs[0].N == g.run.N {
		runs[0] = clone(g.run)
	}
	_, err = s.sched.schedule(name)
	s.sched.mu.Unlock()
	if len(runs) == 0 && err != nil {
		fail(w, http.StatusNotFound, fmt.Sprintf("there is no schedule %s, and it has no runs", name))
		return
	}
	reply(w, http.StatusOK, map[string]any{"time_zone": s.zone, "runs": runs})
}

// apiSchedRun gives one of a schedule's runs, and beside it the agents' runs that it started, each with its steps.
func (s *Server) apiSchedRun(w http.ResponseWriter, r *http.Request, _ caller) {
	name := r.PathValue("name")
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if !scheduleName.MatchString(name) || err != nil || n < 1 {
		fail(w, http.StatusNotFound, "a schedule's run is a schedule's name and a number, from 1")
		return
	}
	run, err := s.store.SchedRun(name, n)
	s.sched.mu.Lock() // a run that goes on, as it is now
	if g := s.sched.going[name]; g != nil && g.run.N == n {
		run, err = clone(g.run), nil
	}
	s.sched.mu.Unlock()
	runs := []RunInfo{}
	if err == nil && run != nil {
		for _, t := range run.Agents {
			if t.Run == "" {
				continue
			}
			info, found, ferr := s.store.Run(t.Agent, t.Run)
			if err = ferr; err != nil {
				break
			}
			if found { // else its first messages are on their way
				info.Agent, info.Job = t.Agent, jobOf(t.Run)
				runs = append(runs, info)
			}
		}
	}
	if err == nil {
		err = s.store.Detail(runs)
	}
	switch {
	case err != nil:
		fail(w, http.StatusInternalServerError, "the run can't be read: "+err.Error())
	case run == nil:
		fail(w, http.StatusNotFound, fmt.Sprintf("schedule %s has no run #%d", name, n))
	default:
		reply(w, http.StatusOK, map[string]any{"time_zone": s.zone, "run": run, "runs": runs})
	}
}

func clone(r *SchedRun) *SchedRun {
	var c SchedRun
	json.Unmarshal(copyOf(r), &c)
	return &c
}

// schedFail answers a scheduler's error.
func schedFail(w http.ResponseWriter, name string, err error) {
	switch {
	case errors.Is(err, errNoSchedule):
		fail(w, http.StatusNotFound, fmt.Sprintf("there is no schedule %s", short(name)))
	case errors.Is(err, errConflict):
		fail(w, http.StatusConflict, strings.TrimPrefix(err.Error(), errConflict.Error()+": "))
	case errors.Is(err, errNotStarted):
		fail(w, http.StatusServiceUnavailable, err.Error())
	default:
		fail(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) apiRunNow(w http.ResponseWriter, r *http.Request, who caller) {
	why, ok := reason(w, r)
	if !ok {
		return
	}
	run, err := s.sched.runNow(r.PathValue("name"), who.name, why)
	if err != nil {
		schedFail(w, r.PathValue("name"), err)
		return
	}
	reply(w, http.StatusCreated, map[string]int64{"run": run.N})
}

func (s *Server) apiStop(w http.ResponseWriter, r *http.Request, who caller) {
	n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
	if err != nil || n < 1 {
		fail(w, http.StatusNotFound, "a schedule's run is a number, from 1")
		return
	}
	why, ok := reason(w, r)
	if !ok {
		return
	}
	what, err := s.sched.stop(r.PathValue("name"), n, who.name, why)
	if err != nil {
		schedFail(w, r.PathValue("name"), err)
		return
	}
	reply(w, http.StatusAccepted, map[string]string{"stopped": what})
}

func (s *Server) apiPause(pause bool) handler {
	return func(w http.ResponseWriter, r *http.Request, who caller) {
		why, ok := reason(w, r)
		if !ok {
			return
		}
		if err := s.sched.pause(r.PathValue("name"), pause, who.name, why); err != nil {
			schedFail(w, r.PathValue("name"), err)
			return
		}
		reply(w, http.StatusOK, map[string]bool{"paused": pause})
	}
}

func (s *Server) apiResumeAnyway(w http.ResponseWriter, r *http.Request, who caller) {
	why, ok := reason(w, r)
	if !ok {
		return
	}
	if err := s.sched.resumeAnyway(r.PathValue("name"), who.name, why); err != nil {
		schedFail(w, r.PathValue("name"), err)
		return
	}
	reply(w, http.StatusOK, map[string]bool{"blocked": false})
}

func (s *Server) apiConfig(w http.ResponseWriter, r *http.Request, _ caller) {
	a, ok := s.agent(w, r)
	if !ok {
		return
	}
	c, why := s.configOf(a)
	switch {
	case c == nil && why != "":
		fail(w, http.StatusNotFound, fmt.Sprintf("the server has nothing of %s's config: %s", a, why))
		return
	case c == nil:
		fail(w, http.StatusNotFound, fmt.Sprintf("the server has nothing of %s's config: it hasn't connected since the server started "+
			"keeping that", a))
		return
	}
	reply(w, http.StatusOK, c)
}
