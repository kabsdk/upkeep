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
	}
	GroupsAnswer struct {
		Groups []GroupInfo `json:"groups"`
	}
	RunsAnswer struct {
		Runs []RunInfo `json:"runs"`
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
		TimeZone string  `json:"time_zone"`
		Entries  []Entry `json:"entries"`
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
	}
	SchedRunsAnswer struct {
		TimeZone string      `json:"time_zone"`
		Runs     []*SchedRun `json:"runs"`
	}
	SchedRunAnswer struct {
		TimeZone string    `json:"time_zone"`
		Run      *SchedRun `json:"run"`
		Runs     []RunInfo `json:"runs"` // the agents' runs that it started, each with its steps
	}
)
