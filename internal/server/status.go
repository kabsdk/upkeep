package server

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/api/upkeepv1"
)

// What an agent says of its own state (decision 47): the runs that blocked it, the reboot that its machine needs, its lease,
// whether it has asked for the reboot, and when its certificates expire. The server keeps the last report of each agent
// in memory, shows it while the agent is connected, and decides nothing by it: the agent sends it again after each
// Welcome, so a server that restarts has it again at once.

// BlockInfo is a run that blocked an agent, as the agent says.
type BlockInfo struct {
	Run   string `json:"run"`
	Step  string `json:"step,omitempty"` // that failed; none if none did, or from an older agent
	Why   string `json:"why"`
	Since int64  `json:"since"` // Unix milliseconds
}

// RebootInfo is the reboot that a step of a run asked for, and that hasn't happened.
type RebootInfo struct {
	Run   string `json:"run"`
	Step  string `json:"step"`
	Since int64  `json:"since"`
	// reboot_limit.window of the agent's config, such as 02:00-05:00, by its machine's clock, or empty for any time.
	Window string `json:"window,omitempty"`
}

// LeaseInfo is an agent's lease in its group: held, or asked for, and then what it waits for.
type LeaseInfo struct {
	Run   string `json:"run"`
	Held  bool   `json:"held"`
	Since int64  `json:"since"`
	Waits string `json:"waits,omitempty"`
}

// CertInfo is when one of an agent's certificates expires: Use is connection, lease or ca.
type CertInfo struct {
	Use   string `json:"use"`
	Until int64  `json:"until"`
}

// agentStatus is an agent's last report, as the server checked it.
type agentStatus struct {
	blocked     []BlockInfo
	moreBlocked int
	reboot      *RebootInfo
	lease       *LeaseInfo
	rebooting   int64     // when it asked for the reboot, in Unix milliseconds, or 0; never after the server heard it
	expires     *CertInfo // its certificate that expires first
	again       []again
	noLease     string // why no run may have the lease now, or ""
	refused     string // why the server couldn't use its last report, which it dropped
	at          int64  // when the server heard it, in Unix milliseconds
}

// again is from when the agent lets the server start a job again, or 0; run is the one that remote_limit.min_interval counts from,
// or "" if it is for the starts of the last hour.
type again struct {
	job, run string
	from     int64
}

// The most that a report may have, as the agent sends it at most.
const (
	maxBlocked    = 16
	maxStatusText = 1 << 10
)

// checkStatus checks a report, as strictly as the rest of what an agent sends. What it says is wrong names the part, and
// never repeats what the agent said, which may be anything.
func checkStatus(st *upkeepv1.AgentStatus) (*agentStatus, error) {
	bad := func(format string, a ...any) error { return errors.New("a status with " + fmt.Sprintf(format, a...)) }
	text := func(s string, n int) bool { return utf8.ValidString(s) && printable(s, n) }
	notime := func(ms int64) bool { return ms < 0 || ms >= 253402300800_000 } // the year 10000: a browser can't show every later one
	out := &agentStatus{moreBlocked: int(st.GetMoreBlocked())}
	n, more := len(st.GetBlocked()), st.GetMoreBlocked()
	switch {
	case n > maxBlocked:
		return nil, bad("%d blocked runs, more than the %d that an agent says", n, maxBlocked)
	case more > 1<<20 || more > 0 && n < maxBlocked:
		return nil, bad("a count of %d more blocked runs beside %d, though an agent counts them only beside %d", more, n, maxBlocked)
	}
	for i, b := range st.GetBlocked() {
		switch which := fmt.Sprintf("blocked run %d of %d", i+1, n); {
		case !runName.MatchString(b.GetRun()):
			return nil, bad("%s, whose name isn't a run's, such as patch-15", which)
		case !text(b.GetWhy(), maxStatusText):
			return nil, bad("%s, whose reason is longer than %d bytes or can't be printed", which, maxStatusText)
		case b.GetStep() != "" && !stepName.MatchString(b.GetStep()): // the page says it beside its own words
			return nil, bad("%s, whose step's name isn't one that a config may have", which)
		case notime(b.GetSinceMs()):
			return nil, bad("%s, blocked since before 1970 or after 9999", which)
		}
		out.blocked = append(out.blocked, BlockInfo{Run: b.GetRun(), Step: b.GetStep(), Why: b.GetWhy(), Since: b.GetSinceMs()})
	}
	if r := st.GetReboot(); r != nil {
		switch {
		case !runName.MatchString(r.GetRun()):
			return nil, bad("a pending reboot whose run's name isn't a run's, such as patch-15")
		case r.GetStep() != "" && !stepName.MatchString(r.GetStep()):
			return nil, bad("a pending reboot whose step's name isn't one that a config may have")
		case notime(r.GetSinceMs()):
			return nil, bad("a reboot pending since before 1970 or after 9999")
		}
		out.reboot = &RebootInfo{Run: r.GetRun(), Step: r.GetStep(), Since: r.GetSinceMs()}
	}
	if l := st.GetLease(); l != nil {
		switch {
		case !runName.MatchString(l.GetRun()):
			return nil, bad("a lease whose run's name isn't a run's, such as patch-15")
		case !text(l.GetWaits(), maxStatusText):
			return nil, bad("a lease whose wait is longer than %d bytes or can't be printed", maxStatusText)
		case notime(l.GetSinceMs()):
			return nil, bad("a lease since before 1970 or after 9999")
		}
		out.lease = &LeaseInfo{Run: l.GetRun(), Held: l.GetHeld(), Since: l.GetSinceMs(), Waits: l.GetWaits()}
	}
	if st.GetRebootingSinceMs() < 0 {
		return nil, bad("a reboot asked for before 1970")
	}
	out.rebooting = st.GetRebootingSinceMs()
	seen := map[string]bool{}
	for _, c := range st.GetCertificates() {
		switch u := c.GetUse(); {
		case u != "connection" && u != "lease" && u != "ca":
			return nil, bad("a certificate for a use that this server doesn't know (it knows connection, lease and ca): an agent " +
				"newer than the server says that; upgrade the server")
		case seen[u]:
			return nil, bad("its %s certificate twice", u)
		case c.GetUntilMs() == 0 || notime(c.GetUntilMs()):
			return nil, bad("its %s certificate without an end", u)
		}
		seen[c.GetUse()] = true
		if out.expires == nil || c.GetUntilMs() < out.expires.Until {
			out.expires = &CertInfo{Use: c.GetUse(), Until: c.GetUntilMs()}
		}
	}
	if n := len(st.GetAgain()); n > maxJobs {
		return nil, bad("%d jobs that may start again, more than the %d that a config has", n, maxJobs)
	}
	seen = map[string]bool{}
	for _, a := range st.GetAgain() {
		switch {
		case !jobName.MatchString(a.GetJob()) || seen[a.GetJob()]:
			return nil, bad("a job that may start again whose name isn't one that a config may have, or that is there twice")
		case notime(a.GetFromMs()):
			return nil, bad("a job that may start again before 1970 or after 9999")
		case a.GetRun() != "" && !runName.MatchString(a.GetRun()):
			return nil, bad("a job that may start again after a run whose name isn't a run's, such as patch-15")
		}
		seen[a.GetJob()] = true
		out.again = append(out.again, again{a.GetJob(), a.GetRun(), a.GetFromMs()})
	}
	if out.noLease = st.GetNoLease(); !text(out.noLease, maxStatusText) {
		return nil, bad("a reason for no lease that is longer than %d bytes or can't be printed", maxStatusText)
	}
	return out, nil
}

// reported keeps an agent's report, if it came on the agent's stream of now. One that it can't use is dropped, and the
// stream goes on, as for a config that it can't use (decision 47): the lease runs through the stream, and the server
// decides nothing by the report. The log warns of it once on each stream, so that an agent can't fill the log, and the
// page has the latest reason.
func (s *Server) reported(sess *session, st *upkeepv1.AgentStatus) {
	a, err := checkStatus(st)
	if err != nil {
		a = &agentStatus{refused: err.Error()}
	}
	// "Down" is counted from when it asked for the reboot, by its clock, but from no later than the server heard of it, so
	// that a clock ahead, or an upkeep-connect that lies, can't keep a machine that is gone from being lost.
	if a.at = s.now().UnixMilli(); a.rebooting > a.at {
		a.rebooting = a.at
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions[sess.name] != sess {
		return
	}
	if err != nil && !sess.warned && s.nameOf(sess.name).said[aboutStream].Take(s.now(), perMinute) {
		sess.warned = true
		s.log.Warn(fmt.Sprintf("%s says something of its state that the server can't use, so its status is only what the "+
			"server knows, and the page says why; the server warns of it once on each stream: %v", sess.name, err), "agent", sess.name)
	}
	s.statuses[sess.name] = a
}

// downSince is since when an agent that isn't connected is down for the reboot that it said it asked for, in Unix
// milliseconds, or 0 if it isn't: once its boot_timeout has passed since then, it is lost.
func (s *Server) downSince(agent string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, cfg := s.statuses[agent], s.configs[agent]
	if st == nil || st.rebooting == 0 || cfg == nil || s.sessions[agent] != nil {
		return 0
	}
	if s.now().Before(time.UnixMilli(st.rebooting).Add(time.Duration(cfg.BootTimeout))) {
		return st.rebooting
	}
	return 0
}

// statusFor is the last report that an agent sent: while it is connected, on its stream of now, as open clears the last
// stream's, and reported takes none from a stream that isn't the agent's any more; while it isn't, on its last stream.
// nil before it has sent one, and after the server started.
func (s *Server) statusFor(agent string) *agentStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statuses[agent]
}

// status is an agent's one status, the first of these that is true (decision 47): lost or down; blocked; config differs, as
// its group's members don't agree; running; certificate expires, within the time at which the agent warns of it; reboot
// pending; paused; state unknown; runs unknown; online. differs is the group whose members disagree, with the agent among
// them, or "". Beside it is what the agent said of itself last: on this stream, or for one that isn't connected, on its
// last, and when.
func (s *Server) status(info *AgentInfo, differs string) {
	st := s.statusFor(info.Name)
	if st != nil && st.refused == "" {
		info.Blocked, info.MoreBlocked, info.Reboot, info.Lease = st.blocked, st.moreBlocked, st.reboot, st.lease
		info.Certificate = st.expires
		if c, _ := s.configOf(info.Name); c != nil && st.reboot != nil {
			r := *st.reboot // the report is everybody's
			r.Window = c.RebootWindow
			info.Reboot = &r
		}
		if st.expires != nil && time.UnixMilli(st.expires.Until).Before(s.now().Add(agentconfig.WarnBefore)) {
			info.Expires = st.expires
		}
	}
	held := s.heldOf(info.Name)
	info.Paused, info.Quarantined = held.Paused, held.Quarantined
	if held.Quarantined != nil {
		info.Status = "quarantined"
		if st != nil && st.refused == "" {
			info.SaidAt = st.at
		}
		return
	}
	if !info.Connected {
		if st != nil && st.refused == "" {
			info.SaidAt = st.at
		}
		if info.DownSince = s.downSince(info.Name); info.DownSince > 0 {
			info.Status = "down"
		} else {
			info.Status, info.LostSince = "lost", s.lostSince(info.Name)
		}
		return
	}
	switch {
	case st == nil:
		info.StateUnknown = "it hasn't said it since it connected, as one that is older than the server doesn't"
	case st.refused != "":
		info.StateUnknown = "what it said of its state can't be used: " + st.refused
	}
	switch {
	case len(info.Blocked) > 0:
		info.Status = "blocked"
	case differs != "":
		info.Status, info.DiffersIn = "config differs", differs
	case info.Running != nil:
		info.Status = "running"
	case info.Expires != nil:
		info.Status = "certificate expires"
	case info.Reboot != nil:
		info.Status = "reboot pending"
	case info.Paused != nil:
		info.Status = "paused"
	case info.StateUnknown != "": // it may be blocked
		info.Status = "state unknown"
	case info.RunsUnknown != "": // one may have failed, or be going on
		info.Status = "runs unknown"
	default:
		info.Status = "online"
	}
}
