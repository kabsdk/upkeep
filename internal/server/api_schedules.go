package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The schedules on the people port (decision 44):
//
//	GET  /api/v1/schedules                           the schedules document, what goes on with each, and warnings
//	PUT  /api/v1/schedules                           a new document: {"revision": N, "schedules": [...], "freezes": [...], "reason": "..."}
//	POST /api/v1/schedules/check                     what a new document would do, without making it: {"schedules": [...],
//	                                                 "freezes": [...], "name": "..."}, the schedule to say more of
//	GET  /api/v1/schedules/coming                    the starts of the next seven days, and which are likely to be in each other's way
//	GET  /api/v1/schedules/changes                   who changed the schedules, when, why and what, the latest first
//	GET  /api/v1/schedules/{name}/now                what a run would do if it started now, for each agent, and why
//	GET  /api/v1/schedules/{name}/first?from=…       which time 2026-12-30 08:00 is, by the server's clock, and its first start from then on
//	GET  /api/v1/schedules/{name}/runs               a schedule's runs, the latest first, with each agent's turn
//	GET  /api/v1/schedules/{name}/runs/{n}           one of them, and beside it the agents' runs, with their steps
//	POST /api/v1/schedules/{name}/run                start a run now: {"reason": "..."}, or once at a time that at names, by the
//	                                                 server's clock: {"reason": "...", "at": "2026-12-30 23:00"}
//	POST /api/v1/schedules/{name}/run/undo           do not start that one: {"reason": "...", "start": ...}
//	POST /api/v1/schedules/{name}/skip               skip its next start, which start names, in Unix milliseconds
//	POST /api/v1/schedules/{name}/skip/undo          make that one after all
//	POST /api/v1/schedules/{name}/runs/{n}/stop      stop a run: the agents that run finish, and no other starts
//	POST /api/v1/schedules/{name}/runs/{n}/stop-waiting
//	                                                 of a run that is stopped: wait for those agents no more, each lost
//	POST /api/v1/schedules/{name}/pause              pause it: {"reason": "..."}, and with until to a time by the server's clock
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
	mux.HandleFunc("POST /api/v1/schedules/check", s.allow("viewer", s.apiCheckSchedules))
	mux.HandleFunc("GET /api/v1/schedules/coming", s.allow("viewer", s.apiComing))
	mux.HandleFunc("GET /api/v1/schedules/changes", s.allow("viewer", s.apiChanges))
	mux.HandleFunc("GET /api/v1/schedules/{name}/now", s.allow("viewer", s.apiNow))
	mux.HandleFunc("GET /api/v1/schedules/{name}/first", s.allow("viewer", s.apiFirst))
	mux.HandleFunc("GET /api/v1/schedules/{name}/runs", s.allow("viewer", s.apiSchedRuns))
	mux.HandleFunc("GET /api/v1/schedules/{name}/runs/{n}", s.allow("viewer", s.apiSchedRun))
	mux.HandleFunc("POST /api/v1/schedules/{name}/run", s.allow("operator", s.apiRunNow))
	mux.HandleFunc("POST /api/v1/schedules/{name}/run/undo", s.allow("operator", s.apiStart(s.sched.unplan)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/skip", s.allow("operator", s.apiStart(s.sched.skip)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/skip/undo", s.allow("operator", s.apiStart(s.sched.unskip)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/runs/{n}/stop", s.allow("operator", s.apiStop(false)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/runs/{n}/stop-waiting", s.allow("operator", s.apiStop(true)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/pause", s.allow("operator", s.apiPause(true)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/resume", s.allow("operator", s.apiPause(false)))
	mux.HandleFunc("POST /api/v1/schedules/{name}/resume-anyway", s.allow("operator", s.apiResumeAnyway))
	mux.HandleFunc("GET /api/v1/agents/{agent}/config", s.allow("viewer", s.apiConfig))
	mux.HandleFunc("POST /api/v1/agents/{agent}/pause", s.allow("operator", s.apiPauseAgent(true)))
	mux.HandleFunc("POST /api/v1/agents/{agent}/resume", s.allow("operator", s.apiPauseAgent(false)))
	mux.HandleFunc("POST /api/v1/agents/{agent}/jobs/{job}/pause", s.allow("operator", s.apiPauseAgent(true)))
	mux.HandleFunc("POST /api/v1/agents/{agent}/jobs/{job}/resume", s.allow("operator", s.apiPauseAgent(false)))
	mux.HandleFunc("POST /api/v1/agents/{agent}/quarantine", s.allow("admin", s.apiQuarantine))
	mux.HandleFunc("POST /api/v1/agents/{agent}/quarantine/end", s.allow("admin", s.apiEndQuarantine))
}

func (s *Server) apiSchedules(w http.ResponseWriter, _ *http.Request, _ caller) {
	doc, status := s.sched.status()
	for i := range status {
		r, err := s.store.LastSchedRun(status[i].Name)
		if err != nil {
			fail(w, http.StatusInternalServerError, "the schedules' runs cannot be read: "+err.Error())
			return
		}
		if r != nil {
			status[i].Last = lastOf(r)
		}
	}
	reply(w, http.StatusOK, SchedulesAnswer{Revision: doc.Revision, TimeZone: s.zone, Schedules: doc.Schedules, Freezes: doc.Freezes, Frozen: s.sched.freezeAt(s.now()), Status: status,
		Warnings: s.sched.warnings()})
}

// oneObject reads a request's body, of at most most bytes, which is one JSON object of what into has, and nothing after it.
func oneObject(body io.Reader, most int64, into any) error {
	all := &io.LimitedReader{R: body, N: most + 1}
	d := json.NewDecoder(all)
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return err
	}
	if d.Decode(&struct{}{}) != io.EOF || all.N == 0 {
		return errors.New("there is more after it")
	}
	return nil
}

// scheduleList is the schedules in a request, and freezeList the freezes.
type (
	scheduleList []Schedule
	freezeList   []Freeze
)

func (l *scheduleList) UnmarshalJSON(data []byte) (err error) {
	*l, err = oneByOne[Schedule](data, "schedules", maxSchedules)
	return err
}

func (l *freezeList) UnmarshalJSON(data []byte) (err error) {
	*l, err = oneByOne[Freeze](data, "freezes", maxFreezes)
	return err
}

// oneByOne reads a list one by one, and no further than the server keeps them: a megabyte of empty ones would take fifty times as much
// memory before it is refused. null is as none given.
func oneByOne[T any](data []byte, what string, most int) ([]T, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if t, err := d.Token(); err != nil || t == nil {
		return nil, err
	} else if t != json.Delim('[') {
		return nil, fmt.Errorf("the %s are not a list", what)
	}
	all := []T{}
	for d.More() {
		if len(all) == most {
			return nil, fmt.Errorf("more than %d %s, which is the most that the Upkeep server keeps", most, what)
		}
		var v T
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		all = append(all, v)
	}
	return all, nil
}

func (s *Server) apiPutSchedules(w http.ResponseWriter, r *http.Request, who caller) {
	var body struct {
		Revision  *int64       `json:"revision"`
		Schedules scheduleList `json:"schedules"`
		Freezes   freezeList   `json:"freezes"`
		Reason    string       `json:"reason"`
	}
	if err := oneObject(r.Body, apiDocument, &body); err != nil {
		fail(w, http.StatusBadRequest, fmt.Sprintf("the body is not {\"revision\": N, \"schedules\": [...], \"freezes\": [...], \"reason\": \"...\"} of at most %d bytes: %v",
			apiDocument, err))
		return
	}
	body.Reason = strings.TrimSpace(body.Reason)
	why := noReason(body.Reason)
	switch {
	case body.Revision == nil:
		fail(w, http.StatusBadRequest, "a change names the revision that it was made from, as GET /api/v1/schedules gives it")
		return
	case body.Schedules == nil:
		fail(w, http.StatusBadRequest, "a change has the schedules, all of them: [] for none")
		return
	case why != "":
		fail(w, http.StatusBadRequest, why)
		return
	}
	doc, what, problems, err := s.sched.put(*body.Revision, body.Schedules, body.Freezes, who.name, body.Reason)
	switch {
	case errors.Is(err, errConflict):
		reply(w, http.StatusConflict, map[string]any{"error": strings.TrimPrefix(err.Error(), errConflict.Error()+": "),
			"revision": doc.Revision})
	case errors.Is(err, errNotStarted):
		fail(w, http.StatusServiceUnavailable, err.Error())
	case err != nil:
		fail(w, http.StatusInternalServerError, err.Error())
	case len(problems) > 0:
		reply(w, http.StatusBadRequest, map[string]any{"error": "the schedules were not changed: " + strings.Join(problems, "; "),
			"problems": problems})
	default:
		if what == nil {
			what = []string{}
		}
		_, over, _ := checkFreezes(body.Freezes, nil, s.now(), s.sched.loc)
		reply(w, http.StatusOK, map[string]any{"revision": doc.Revision, "what": what, "warnings": append(append([]string{}, over...), s.sched.warnings()...)})
	}
}

// apiCheckSchedules says what a change would do. A viewer may ask, as nothing changes.
func (s *Server) apiCheckSchedules(w http.ResponseWriter, r *http.Request, _ caller) {
	var body struct {
		Schedules scheduleList `json:"schedules"`
		Freezes   freezeList   `json:"freezes"`
		Name      string       `json:"name"`
	}
	err := oneObject(r.Body, apiDocument, &body)
	if err == nil && body.Schedules == nil {
		err = errors.New("it has no schedules, all of them: [] for none")
	}
	if err != nil {
		fail(w, http.StatusBadRequest, fmt.Sprintf("the body is not {\"schedules\": [...], \"freezes\": [...], \"name\": \"...\"} of at most %d bytes: %v", apiDocument, err))
		return
	}
	select { // it can take a while with many schedules, and anybody who can look may ask
	case s.trying <- struct{}{}:
		defer func() { <-s.trying }()
	case <-time.After(findFor):
		fail(w, http.StatusTooManyRequests, "others check a change of the schedules now; try again soon")
		return
	case <-r.Context().Done():
		return
	}
	t := s.sched.try(body.Schedules, body.Freezes, body.Name)
	if t.Schedule != nil {
		var last int64
		if t.Usually, t.AtMost, last, err = s.newPast(r.Context()).takes(*t.Schedule); err != nil {
			fail(w, http.StatusInternalServerError, "the runs cannot be read: "+err.Error())
			return
		}
		if open := t.Schedule.open().Milliseconds(); open > 0 && last >= open {
			t.Warnings = append(t.Warnings, "going by past runs, it can last longer than the window, and the last agents may not get their turn")
		}
	}
	reply(w, http.StatusOK, t)
}

// past is what the agents' past runs say of how long their jobs take. It reads those of an agent's job once.
type past struct {
	known
	ctx  context.Context
	s    *Server
	read map[[2]string][]int64
}

func (s *Server) newPast(ctx context.Context) *past {
	return &past{known: s.view(), ctx: ctx, s: s, read: map[[2]string][]int64{}}
}

// took is how long the last runs of an agent's job took, of those that passed and did something, the shortest first.
func (p *past) took(agent, job string) ([]int64, error) {
	const runsOfEach = 10
	key := [2]string{agent, job}
	if took, done := p.read[key]; done {
		return took, nil
	}
	runs, err := p.s.store.JobRuns(p.ctx, agent, job, runsOfEach)
	if err != nil {
		return nil, err
	}
	var took []int64
	for _, r := range runs {
		if slices.Contains(passes, r.Result) && r.Result != "nothing to do" {
			took = append(took, r.Ended-r.Started)
		}
	}
	slices.Sort(took)
	p.read[key] = took
	return took, nil
}

// takes is how long a schedule's run usually takes, and at most, in milliseconds, by the last runs of its job on each of its
// agents that passed: 0 if one has none. last is how long after its start its last agent then starts.
func (p *past) takes(sc Schedule) (usually, most, last int64, err error) {
	agents, _ := p.agents(sc)
	var mid, longest []turnOf
	for _, a := range agents {
		took, err := p.took(a, sc.Job)
		if err != nil || len(took) == 0 {
			return 0, 0, 0, err
		}
		group := ""
		if c := p.configs[a]; c != nil {
			group = c.Group
		}
		mid, longest = append(mid, turnOf{group, took[(len(took)-1)/2]}), append(longest, turnOf{group, took[len(took)-1]})
	}
	usually, _ = lasts(mid, sc)
	most, last = lasts(longest, sc)
	return usually, most, last, nil
}

// turnOf is how long an agent's turn takes, and its group, of which one member runs at a time.
type turnOf struct {
	group string
	took  int64
}

// lasts is how long a schedule's run takes with these turns, as drive starts them: as many at once as it has, one of a
// group, and the wait before the place of one that ended is taken again. last is when the last of them starts.
func lasts(turns []turnOf, sc Schedule) (total, last int64) {
	free := make([]int64, min(max(sc.AtOnce, 1), max(len(turns), 1))) // when each place is free
	busy := map[string]int64{}                                        // until when a group's member runs
	for now := int64(0); len(turns) > 0; {
		i := slices.IndexFunc(turns, func(t turnOf) bool { return t.group == "" || busy[t.group] <= now })
		n := slices.IndexFunc(free, func(t int64) bool { return t <= now })
		if i >= 0 && n >= 0 {
			ends := now + turns[i].took
			total, last = max(total, ends), now
			free[n], busy[turns[i].group] = ends+sc.wait().Milliseconds(), ends
			turns = slices.Delete(turns, i, i+1)
			continue
		}
		next := int64(math.MaxInt64)
		for _, t := range slices.Concat(free, slices.Collect(maps.Values(busy))) {
			if t > now {
				next = min(next, t)
			}
		}
		now = next
	}
	return total, last
}

func (s *Server) apiChanges(w http.ResponseWriter, r *http.Request, _ caller) {
	after, _, ok := paged(w, url.Values{"before": r.URL.Query()["before"]})
	if !ok {
		return
	}
	all, err := s.store.Changes(r.Context(), after, changesLimit+1)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the changes cannot be read: "+err.Error())
		return
	}
	more := ""
	if len(all) > changesLimit {
		all = all[:changesLimit]
		more = all[changesLimit-1].place().String()
	}
	reply(w, http.StatusOK, ChangesAnswer{s.zone, all, more})
}

func (s *Server) apiSchedRuns(w http.ResponseWriter, r *http.Request, _ caller) {
	name := r.PathValue("name")
	if !scheduleName.MatchString(name) {
		fail(w, http.StatusNotFound, fmt.Sprintf("%s is not a schedule's name", short(name)))
		return
	}
	var before int64
	if x := r.URL.Query().Get("before"); x != "" {
		var err error
		if before, err = strconv.ParseInt(x, 10, 64); err != nil || before < 1 {
			fail(w, http.StatusBadRequest, "before is the number of a run of the schedule, such as 55")
			return
		}
	}
	runs, err := s.store.SchedRuns(name, before, schedRuns+1)
	if err != nil {
		fail(w, http.StatusInternalServerError, "the runs cannot be read: "+err.Error())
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
	more := ""
	if len(runs) > schedRuns {
		runs = runs[:schedRuns]
		more = strconv.FormatInt(runs[schedRuns-1].N, 10)
	}
	reply(w, http.StatusOK, SchedRunsAnswer{s.zone, runs, more})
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
		fail(w, http.StatusInternalServerError, "the run cannot be read: "+err.Error())
	case run == nil:
		why := fmt.Sprintf("there is no schedule %s #%d", name, n)
		if newest, _ := s.store.SchedRuns(name, 0, 1); len(newest) > 0 && n < newest[0].N {
			why = fmt.Sprintf("schedule %s #%d is not kept any more: the Upkeep server has the last %d of each schedule. Its agents' runs are still on their own pages", name, n, keptRuns)
		}
		fail(w, http.StatusNotFound, why)
	default:
		reply(w, http.StatusOK, SchedRunAnswer{s.zone, run, runs})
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
	case failInTheWay(w, err):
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
	var body struct {
		given
		At      clockText `json:"at"`
		Despite Despite   `json:"despite"`
	}
	if !body.read(w, r, &body, `{"reason": "...", "at": "2026-12-30 23:00", "despite": ["pause", "freeze"]}, where at and despite may be left out`) {
		return
	}
	if why := body.Despite.wrong(); why != "" {
		fail(w, http.StatusBadRequest, why)
		return
	}
	if body.At != "" {
		start, err := s.sched.ahead(string(body.At))
		if err != nil {
			fail(w, http.StatusBadRequest, "at: "+err.Error())
			return
		}
		if err := s.sched.plan(r.PathValue("name"), start, who.name, body.Reason, body.Despite...); err != nil {
			schedFail(w, r.PathValue("name"), err)
			return
		}
		reply(w, http.StatusAccepted, StartedAnswer{Start: start, Frozen: s.sched.freezeAt(time.UnixMilli(start))})
		return
	}
	run, err := s.sched.runNow(r.PathValue("name"), who.name, body.Reason, body.Despite...)
	if err != nil {
		schedFail(w, r.PathValue("name"), err)
		return
	}
	reply(w, http.StatusCreated, StartedAnswer{Run: run.N, Frozen: s.sched.freezeAt(s.now())})
}

// apiFirst is for whoever is about to pause a schedule until a time, or to ask for a run at one.
func (s *Server) apiFirst(w http.ResponseWriter, r *http.Request, _ caller) {
	from, err := s.sched.ahead(r.URL.Query().Get("from"))
	if err != nil {
		fail(w, http.StatusBadRequest, "from: "+err.Error())
		return
	}
	first, past, frozen, err := s.sched.firstFrom(r.PathValue("name"), from)
	if err != nil {
		schedFail(w, r.PathValue("name"), err)
		return
	}
	answer := FirstAnswer{TimeZone: s.zone, From: from, Past: past, Frozen: frozen}
	if !first.IsZero() {
		answer.First = first.UnixMilli()
	}
	reply(w, http.StatusOK, answer)
}

// apiTime is for whoever is about to give an agent's pause an end.
func (s *Server) apiTime(w http.ResponseWriter, r *http.Request, _ caller) {
	at, err := s.sched.ahead(r.URL.Query().Get("at"))
	if err != nil {
		fail(w, http.StatusBadRequest, "at: "+err.Error())
		return
	}
	reply(w, http.StatusOK, TimeAnswer{TimeZone: s.zone, At: at})
}

// apiStart does something with one start of a schedule, which the request names: the page and its reader may be behind.
func (s *Server) apiStart(do func(name string, start int64, by, reason string) error) handler {
	return func(w http.ResponseWriter, r *http.Request, who caller) {
		var body struct {
			given
			Start int64 `json:"start"`
		}
		if !body.read(w, r, &body, `{"reason": "...", "start": 1798160400000}`) {
			return
		}
		if body.Start == 0 {
			fail(w, http.StatusBadRequest, "start is needed: which start is meant, in Unix milliseconds, as GET /api/v1/schedules says it")
			return
		}
		if err := do(r.PathValue("name"), body.Start, who.name, body.Reason); err != nil {
			schedFail(w, r.PathValue("name"), err)
			return
		}
		reply(w, http.StatusOK, map[string]int64{"start": body.Start})
	}
}

// apiStop stops a schedule's run, or waits no more for the agents of one that is stopped. They are two requests, so that
// neither a second person nor one who got no answer does the second by asking for the first again.
func (s *Server) apiStop(forget bool) handler {
	return func(w http.ResponseWriter, r *http.Request, who caller) {
		n, err := strconv.ParseInt(r.PathValue("n"), 10, 64)
		if err != nil || n < 1 {
			fail(w, http.StatusNotFound, "a schedule's run is a number, from 1")
			return
		}
		why, ok := reason(w, r)
		if !ok {
			return
		}
		what, err := s.sched.stop(r.PathValue("name"), n, forget, who.name, why)
		if err != nil {
			schedFail(w, r.PathValue("name"), err)
			return
		}
		reply(w, http.StatusAccepted, map[string]string{"stopped": what})
	}
}

func (s *Server) apiPause(pause bool) handler {
	return func(w http.ResponseWriter, r *http.Request, who caller) {
		var why string
		var until int64
		var ok bool
		if pause {
			why, until, ok = s.reasonUntil(w, r)
		} else {
			why, ok = reason(w, r)
		}
		if !ok {
			return
		}
		if err := s.sched.pause(r.PathValue("name"), pause, until, who.name, why); err != nil {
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
	if c == nil {
		fail(w, http.StatusNotFound, noConfig(a, why))
		return
	}
	reply(w, http.StatusOK, c)
}
