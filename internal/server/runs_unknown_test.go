package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

// unreadable is a store whose runs cannot be read.
type unreadable struct{ Store }

func (unreadable) Runs(context.Context, RunQuery) ([]RunInfo, error) {
	return nil, errors.New("the disk")
}
func (unreadable) LastRuns(string, ...string) ([]RunInfo, error) { return nil, errors.New("the disk") }

// halfReadable is a store that only fails to find an agent's last change.
type halfReadable struct{ Store }

func (halfReadable) LastChange(string, []string) (*RunInfo, *RunInfo, error) {
	return nil, nil, errors.New("the disk")
}

// noNewest is one that only fails to find a job's newest run, or its newest success.
type noNewest struct {
	Store
	success bool
}

func (s noNewest) Newest(agent, job string, results ...string) (*RunInfo, error) {
	if s.success == (len(results) > 0) {
		return nil, errors.New("the disk")
	}
	return s.Store.Newest(agent, job, results...)
}

// Whoever goes away before the answer is there puts nothing in the journal.
func TestAgentsAskedAndGone(t *testing.T) {
	pp := newPeople(t, "a.example.com", "b.example.com")
	pp.srv.mu.Lock()
	pp.srv.configs["b.example.com"] = &AgentConfig{Jobs: []JobInfo{{Name: "patch"}}}
	pp.srv.mu.Unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, query := range []string{"", "?job=patch"} {
		w := httptest.NewRecorder()
		pp.srv.apiAgents(w, httptest.NewRequestWithContext(ctx, "GET", "/api/v1/agents"+query, nil), caller{})
		if log := pp.logs.String(); strings.Contains(log, "cannot read") || w.Body.Len() > 0 {
			t.Errorf("%q: answered %q, and said:\n%s", query, w.Body, log)
		}
	}
}

// An agent whose runs the server cannot read is not shown as one that is well and never ran anything.
func TestUnreadableRunsShown(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.mu.Lock()
	pp.srv.sessions["a.example.com"] = &session{name: "a.example.com"}
	pp.srv.statuses["a.example.com"] = &agentStatus{at: pp.clock().UnixMilli()}
	pp.srv.configs["a.example.com"] = &AgentConfig{Jobs: []JobInfo{{Name: "patch", Lease: true}}}
	pp.srv.mu.Unlock()
	for query, broken := range map[string][]Store{"": {unreadable{pp.srv.store}, halfReadable{pp.srv.store}}, "?job=patch": {noNewest{pp.srv.store, false}, noNewest{pp.srv.store, true}}} {
		for _, st := range broken {
			pp.srv.store = st
			resp, body := pp.get("GET", "/api/v1/agents"+query, "op-token-of-at-least-32-characters")
			var got struct{ Agents []AgentInfo }
			if err := json.Unmarshal([]byte(body), &got); err != nil || resp.StatusCode != 200 || len(got.Agents) != 1 {
				t.Fatalf("%d %v %s", resp.StatusCode, err, body)
			}
			if a := got.Agents[0]; a.Status != "runs unknown" || a.RunsUnknown == "" {
				t.Errorf("%T: nothing says that its runs cannot be read: %s", st, body)
			}
		}
	}
}
