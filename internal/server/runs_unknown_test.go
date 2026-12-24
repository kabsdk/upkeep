package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// unreadable is a store whose runs can't be read.
type unreadable struct{ Store }

func (unreadable) Runs(context.Context, RunQuery) ([]RunInfo, error) {
	return nil, errors.New("the disk")
}
func (unreadable) LastRuns(string, ...string) ([]RunInfo, error) { return nil, errors.New("the disk") }

// An agent whose runs the server can't read isn't shown as one that is well and never ran anything.
func TestUnreadableRunsShown(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.store = unreadable{pp.srv.store}
	pp.srv.mu.Lock()
	pp.srv.sessions["a.example.com"] = &session{name: "a.example.com"}
	pp.srv.statuses["a.example.com"] = &agentStatus{at: pp.clock().UnixMilli()}
	pp.srv.mu.Unlock()
	resp, body := pp.get("GET", "/api/v1/agents", "op-token-of-at-least-32-characters")
	var got struct{ Agents []AgentInfo }
	if err := json.Unmarshal([]byte(body), &got); err != nil || resp.StatusCode != 200 || len(got.Agents) != 1 {
		t.Fatalf("%d %v %s", resp.StatusCode, err, body)
	}
	if a := got.Agents[0]; a.Status != "runs unknown" || a.RunsUnknown == "" {
		t.Errorf("nothing says that its runs can't be read: %s", body)
	}
}
