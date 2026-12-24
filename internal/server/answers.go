package server

// What the API answers to its GETs, where that isn't a type of its own. test/page/api.json says it to the UI demo.
type (
	MeAnswer struct {
		Name    string `json:"name"`
		Role    string `json:"role"`
		Via     string `json:"via"`   // token, upkeepctl or sign-in
		Until   int64  `json:"until"` // Unix milliseconds
		Changes bool   `json:"changes"`
		// Its sign-in could change something once a second factor is confirmed.
		SecondFactor bool `json:"second_factor"`
	}
	ServerAnswer struct {
		Name         string     `json:"name"`
		Version      string     `json:"version"`
		Started      int64      `json:"started"` // Unix milliseconds
		TimeZone     string     `json:"time_zone"`
		Agents       int        `json:"agents"`
		Connected    int        `json:"connected"`
		Certificates []CertInfo `json:"certificates"`
		Schedules    int        `json:"schedules"`
		Revision     int64      `json:"revision"`
	}
	AgentsAnswer struct {
		Agents []AgentInfo `json:"agents"`
		// With ?job=, that job, which only the agents above have by their configs; those that don't have it, and those whose config the
		// server doesn't know. An older server says nothing of it, and gives all agents.
		Job     string   `json:"job,omitempty"`
		Without []string `json:"without,omitempty"`
		Unknown []string `json:"unknown,omitempty"`
	}
	GroupsAnswer struct {
		Groups []GroupInfo `json:"groups"`
	}
	RunsAnswer struct {
		Runs []RunInfo `json:"runs"`
		More string    `json:"more,omitempty"` // what to send as before to get those after them; none at the end
		// Of all the agents' runs together, how many more each of these has between the first and the last.
		LeftOut map[string]int `json:"left_out,omitempty"`
	}
	RunAnswer struct {
		Run RunInfo `json:"run"`
		// The runs of its job right before it and right after it, if there are any.
		Older string `json:"older,omitempty"`
		Newer string `json:"newer,omitempty"`
	}
	FactsAnswer struct {
		Agents map[string]map[string]map[string]string `json:"agents"` // agent → job → key → value
	}
	AgentFactsAnswer struct {
		Facts []AgentFact `json:"facts"`
	}
	RunFactsAnswer struct {
		Facts []RunFact `json:"facts"`
	}
	ActivityAnswer struct {
		TimeZone string         `json:"time_zone"`
		Entries  []Entry        `json:"entries"`
		More     string         `json:"more,omitempty"`     // as RunsAnswer's
		LeftOut  map[string]int `json:"left_out,omitempty"` // as RunsAnswer's, of runs and connections
		// Since when, in Unix milliseconds, the server has all entries of a kind, for the kinds of which it dropped older ones.
		KeptFrom map[string]int64 `json:"kept_from,omitempty"`
	}
	SchedulesAnswer struct {
		Revision  int64            `json:"revision"`
		TimeZone  string           `json:"time_zone"`
		Schedules []Schedule       `json:"schedules"`
		Status    []ScheduleStatus `json:"status"`
		Warnings  []string         `json:"warnings"`
	}
	ChangesAnswer struct {
		TimeZone string   `json:"time_zone"`
		Changes  []Change `json:"changes"`
		More     string   `json:"more,omitempty"` // as RunsAnswer's
	}
	SchedRunsAnswer struct {
		TimeZone string      `json:"time_zone"`
		Runs     []*SchedRun `json:"runs"`
		More     string      `json:"more,omitempty"` // as RunsAnswer's
	}
	SchedRunAnswer struct {
		TimeZone string    `json:"time_zone"`
		Run      *SchedRun `json:"run"`
		Runs     []RunInfo `json:"runs"` // the agents' runs that it started, each with its steps
	}
)
