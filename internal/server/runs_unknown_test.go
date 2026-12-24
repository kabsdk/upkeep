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

// halfReadable is a store that only fails to find an agent's last change.
type halfReadable struct{ Store }

func (halfReadable) Newest(string, []string, ...string) (RunInfo, bool, error) {
	return RunInfo{}, false, errors.New("the disk")
}

// An agent whose runs the server can't read isn't shown as one that is well and never ran anything.
func TestUnreadableRunsShown(t *testing.T) {
	pp := newPeople(t, "a.example.com")
	pp.srv.mu.Lock()
	pp.srv.sessions["a.example.com"] = &session{name: "a.example.com"}
	pp.srv.statuses["a.example.com"] = &agentStatus{at: pp.clock().UnixMilli()}
	pp.srv.configs["a.example.com"] = &AgentConfig{Jobs: []JobInfo{{Name: "patch", Lease: true}}}
	pp.srv.mu.Unlock()
	for _, broken := range []Store{unreadable{pp.srv.store}, halfReadable{pp.srv.store}} {
		pp.srv.store = broken
		resp, body := pp.get("GET", "/api/v1/agents", "op-token-of-at-least-32-characters")
		var got struct{ Agents []AgentInfo }
		if err := json.Unmarshal([]byte(body), &got); err != nil || resp.StatusCode != 200 || len(got.Agents) != 1 {
			t.Fatalf("%d %v %s", resp.StatusCode, err, body)
		}
		if a := got.Agents[0]; a.Status != "runs unknown" || a.RunsUnknown == "" {
			t.Errorf("%T: nothing says that its runs can't be read: %s", broken, body)
		}
	}
}
