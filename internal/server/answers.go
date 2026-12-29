package server

// What the API answers to its GETs, where that is not a type of its own. test/page/api.json says it to the UI demo.
type (
	MeAnswer struct {
		Name    string `json:"name"`
		Role    string `json:"role"`
		Via     string `json:"via"`             // token, upkeepctl, sign-in or root
		Until   int64  `json:"until,omitempty"` // Unix milliseconds, and none for root
		Changes bool   `json:"changes"`
		// Its sign-in could change something once a second factor is confirmed.
		SecondFactor bool `json:"second_factor"`
	}
	ServerAnswer struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		Started   int64  `json:"started"` // Unix milliseconds
		TimeZone  string `json:"time_zone"`
		Agents    int    `json:"agents"`
		Connected int    `json:"connected"`
		Schedules int    `json:"schedules"`
		Revision  int64  `json:"revision"`
		// Until when the certificate is good that people.tls names, in Unix milliseconds, or none if it names none.
		PeopleCertificateUntil int64 `json:"people_certificate_until,omitempty"`
		AboutList
	}
	// AboutList is what somebody has to see to in the server's list of machines.
	AboutList struct {
		// Why the server cannot use it, and goes on with the one it had; and the lines of it that are not right.
		ListProblem string   `json:"list_problem,omitempty"`
		ListLines   []string `json:"list_lines,omitempty"`
		// Who was not let in within the last hour or so, by names that are not in the list or without one, the last first.
		Refused []Refusal `json:"refused,omitempty"`
		// Who is quarantined and is not in the list, by name.
		AlsoQuarantined []QuarantinedToo `json:"also_quarantined,omitempty"`
	}
	AgentsAnswer struct {
		Agents []AgentInfo `json:"agents"`
		// With ?job=, that job, which only the agents above have by their configs; those that do not have it, and those whose config the
		// server does not know. An older server says nothing of it, and gives all agents.
		Job     string   `json:"job,omitempty"`
		Without []string `json:"without,omitempty"`
		Unknown []string `json:"unknown,omitempty"`
		AboutList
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
		Older       string  `json:"older,omitempty"`
		Newer       string  `json:"newer,omitempty"`
		ScheduleRun *TurnOf `json:"schedule_run,omitempty"` // that it is a turn of
	}
	// TurnOf is a schedule's run, by its number.
	TurnOf struct {
		Schedule string `json:"schedule"`
		N        int64  `json:"n"`
	}
	FactsAnswer struct {
		Agents map[string]map[string]map[string]string   `json:"agents"` // agent → job → key → value
		From   map[string]map[string]map[string]FactFrom `json:"from"`   // the same way
	}
	FactRunsAnswer struct {
		Values []FactRun `json:"values"`
		More   string    `json:"more,omitempty"` // as RunsAnswer's
	}
	AgentFactsAnswer struct {
		Facts []AgentFact `json:"facts"`
	}
	RunFactsAnswer struct {
		Facts []RunFact `json:"facts"`
	}
	// The config that a run began with, and those to compare it with: each without its File if that is the same one.
	RunConfigAnswer struct {
		ConfigVersion
		Now    LastConfig    `json:"now"`              // the agent's config now
		Passed *PassedConfig `json:"passed,omitempty"` // for a run that ended without passing: the job's last run before it that passed
	}
	ActivityAnswer struct {
		TimeZone string         `json:"time_zone"`
		Entries  []Entry        `json:"entries"`
		More     string         `json:"more,omitempty"`     // as RunsAnswer's
		LeftOut  map[string]int `json:"left_out,omitempty"` // as RunsAnswer's, of runs and connections
		// What the server had more of than it keeps, the latest first.
		Dropped []Dropped `json:"dropped,omitempty"`
	}
	FirstAnswer struct {
		TimeZone string `json:"time_zone"`
		From     int64  `json:"from"`            // the time that was asked for, in Unix milliseconds
		First    int64  `json:"first,omitempty"` // the schedule's first start from then on
		// The freeze that First goes past.
		Past *Freeze `json:"past,omitempty"`
		// The freeze that From is in: a run that a person asks for then is made all the same.
		Frozen *Freeze `json:"frozen,omitempty"`
	}
	// To a person who started a run of a schedule, or asked for one at a time of theirs.
	StartedAnswer struct {
		Run    int64   `json:"run,omitempty"`
		Start  int64   `json:"start,omitempty"`  // of the one that they asked for, in Unix milliseconds
		Frozen *Freeze `json:"frozen,omitempty"` // the freeze in which it is made all the same
	}
	// To a person whose start is not made, as it would pass a pause or a freeze that the request does not name.
	NotMadeAnswer struct {
		Error   string  `json:"error"`
		Despite Despite `json:"despite"` // what it would have to name: pause, freeze
	}
	// To a person who asked an agent to run a job.
	AskedAnswer struct {
		Run    string  `json:"run"`
		Frozen *Freeze `json:"frozen,omitempty"` // the freeze in which it runs all the same
	}
	SchedulesAnswer struct {
		Revision  int64            `json:"revision"`
		TimeZone  string           `json:"time_zone"`
		Schedules []Schedule       `json:"schedules"`
		Freezes   []Freeze         `json:"freezes"`          // those that are not over
		Frozen    *Freeze          `json:"frozen,omitempty"` // the one that there is now
		Status    []ScheduleStatus `json:"status"`
		Warnings  []string         `json:"warnings"`
	}
	// What a run of the schedule would do if it started now, as far as the server knows: each agent decides at its turn.
	NowAnswer struct {
		TimeZone string  `json:"time_zone"`
		At       int64   `json:"at"` // Unix milliseconds: as it was then
		Job      string  `json:"job"`
		AtOnce   int     `json:"at_once"`
		Runs     int     `json:"runs"`              // how many of the agents would run it
		Going    int64   `json:"going,omitempty"`   // the schedule's run that goes on, and has to end first
		Off      string  `json:"off,omitempty"`     // blocked: nobody starts a run. paused: a person's run has to name that
		Outside  string  `json:"outside,omitempty"` // days or window: that of the schedule which now is not in. A person's run goes all the same
		Frozen   *Freeze `json:"frozen,omitempty"`  // the freeze that is on: a person's run has to name that
		// The schedule's own, for Outside.
		Days   []string `json:"days,omitempty"`
		Window string   `json:"window,omitempty"`
		// What it cannot say of the targets, such as a group whose members do not agree: a run skips those.
		Notes  []string  `json:"notes,omitempty"`
		Agents []NowTurn `json:"agents"` // in the order of their turns
	}
	ComingAnswer struct {
		TimeZone string        `json:"time_zone"`
		Days     int           `json:"days"` // how far it looks
		Starts   []ComingStart `json:"starts"`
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
	TimeAnswer struct {
		TimeZone string `json:"time_zone"`
		At       int64  `json:"at"` // Unix milliseconds of the time that was asked about
	}
	SchedRunAnswer struct {
		TimeZone string    `json:"time_zone"`
		Run      *SchedRun `json:"run"`
		Runs     []RunInfo `json:"runs"` // the agents' runs that it started, each with its steps
	}
)
