package agentconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Problem is one thing wrong with a config, at a field such as jobs.patch.run.
type Problem struct {
	Field string
	Msg   string
}

func (p Problem) String() string {
	if p.Field == "" {
		return p.Msg
	}
	return p.Field + ": " + p.Msg
}

// Report is what Check found.
type Report struct {
	Config *Config // nil when the file couldn't be read or parsed
	// Problems make the config unusable: the agent refuses to start with it, and Ansible doesn't install it.
	Problems []Problem
	// Warnings don't stop the agent, but something needs attention, such as a certificate that isn't there yet.
	Warnings []Problem

	programs map[string]*programProblem // a program used in several commands is reported once
	order    []string
}

type programProblem struct {
	field string
	err   error
	more  int
}

// programProblem notes a problem with a command's program, once per program however often it is used.
func (r *Report) programProblem(field, prog string, err error) {
	if r.programs == nil {
		r.programs = map[string]*programProblem{}
	}
	if p, ok := r.programs[prog]; ok {
		p.more++
		return
	}
	r.programs[prog] = &programProblem{field: field, err: err}
	r.order = append(r.order, prog)
}

func (r *Report) flushPrograms() {
	for _, prog := range r.order {
		p := r.programs[prog]
		msg := p.err.Error()
		if p.more > 0 {
			msg += fmt.Sprintf(" (and %d more %s of it)", p.more, map[bool]string{true: "use", false: "uses"}[p.more == 1])
		}
		r.Problems = append(r.Problems, Problem{p.field, msg})
	}
	r.programs, r.order = nil, nil
}

// OK says whether the config can be used.
func (r *Report) OK() bool { return len(r.Problems) == 0 }

func (r *Report) problem(field, format string, a ...any) {
	r.Problems = append(r.Problems, Problem{field, fmt.Sprintf(format, a...)})
}

func (r *Report) warn(field, format string, a ...any) {
	r.Warnings = append(r.Warnings, Problem{field, fmt.Sprintf(format, a...)})
}

// CheckFile reads the config at path and checks it, with files checked as f says.
//
// The config file's own owner and mode are a warning here, because Ansible checks a copy of the file in its own
// temporary directory before it puts it in place. The agent itself refuses a config that root doesn't own.
func CheckFile(path string, f Files) *Report {
	r := &Report{}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	data, err := readLimited(path)
	if err != nil {
		r.problem("", "%v", err)
		return r
	}
	if err := f.trusted(path, readable); err != nil {
		r.warn("", "%v; the agent refuses to start with a config that root doesn't own or that others can write", err)
	}
	c, err := Parse(data)
	if err != nil {
		r.problem("", "%v", err)
		return r
	}
	r.Config = c
	check(c, f, r)
	return r
}

func readLimited(path string) ([]byte, error) {
	// Stat first: opening a FIFO or a device could block or read forever.
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s isn't a regular file", path)
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	data, err := io.ReadAll(io.LimitReader(fh, MaxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxSize {
		return nil, fmt.Errorf("%s is more than %d bytes; a config is at most %d", path, MaxSize, MaxSize)
	}
	return data, nil
}

// Check checks a parsed config, with files checked as f says.
func Check(c *Config, f Files) *Report {
	r := &Report{Config: c}
	check(c, f, r)
	return r
}

var (
	jobName   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	groupName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	window    = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])-([01][0-9]|2[0-3]):([0-5][0-9])$`)
)

// Limits on a command, well above anything a real one needs.
const (
	maxArgs   = 64
	maxArgLen = 4096
	peerToken = "{peer}"
)

func check(c *Config, f Files, r *Report) {
	if c.Version != 1 {
		if c.Version == 0 {
			r.problem("version", "missing; this agent reads version 1")
		} else {
			r.problem("version", "%d isn't known; this agent reads version 1", c.Version)
		}
	}
	if c.AgentName == "" {
		r.problem("agent_name", "missing; it is the agent's full name, such as ldap01.infra.example.com")
	} else if msg := fqdnProblem(c.AgentName); msg != "" {
		r.problem("agent_name", "%s", msg)
	}
	checkServer(c, r)
	checkTLS(c, f, r)
	checkPositive(r, "connection.keepalive", c.Connection.Keepalive)
	checkPositive(r, "connection.reconnect_min", c.Connection.ReconnectMin)
	checkPositive(r, "connection.reconnect_max", c.Connection.ReconnectMax)
	if c.Connection.ReconnectMax.Duration < c.Connection.ReconnectMin.Duration {
		r.problem("connection.reconnect_max", "%s is less than reconnect_min, %s", c.Connection.ReconnectMax,
			c.Connection.ReconnectMin)
	}
	checkPositive(r, "check_timeout", c.CheckTimeout)
	checkRetry(r, "post_check", c.PostCheck)
	checkJobs(c, f, r)
	checkRebootLimit(c, r)
	checkRuns(c, r)
	checkGroup(c, f, r)
	checkPaths(c, f, r)
	for i, cmd := range c.Checks {
		// Only anchors live here; the jobs that use them are checked. Still, nothing here may be malformed.
		if len(cmd) == 0 {
			r.problem(fmt.Sprintf("checks[%d]", i), "an empty command")
		}
	}
	r.flushPrograms()
}

// fqdnProblem says what is wrong with name as a full, lower-case DNS name, or "".
func fqdnProblem(name string) string {
	if len(name) > 253 {
		return fmt.Sprintf("%q is longer than 253 characters", name)
	}
	if strings.ToLower(name) != name {
		return fmt.Sprintf("%q has capital letters; write the name in lower case, as everywhere else in Upkeep", name)
	}
	if net.ParseIP(name) != nil {
		return fmt.Sprintf("%q is an IP address; use the machine's full DNS name", name)
	}
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	if strings.HasSuffix(name, ".") {
		return fmt.Sprintf("%q ends with a dot; leave it out", name)
	}
	if len(labels) < 2 {
		return fmt.Sprintf("%q isn't a full name; use the full DNS name, such as %s.infra.example.com", name, name)
	}
	for _, l := range labels {
		if !dnsLabel.MatchString(l) {
			return fmt.Sprintf("%q isn't a valid DNS name: each part is 1 to 63 letters, digits and hyphens, "+
				"and doesn't start or end with a hyphen", name)
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return fmt.Sprintf("%q ends in a number; use the machine's full DNS name", name)
	}
	return ""
}

func checkServer(c *Config, r *Report) {
	s := c.UpkeepServer
	if s.Name == "" {
		r.problem("upkeep_server.name", "missing; it is the Upkeep server's full name, as in its certificate")
		return
	}
	if msg := fqdnProblem(s.Name); msg != "" {
		r.problem("upkeep_server.name", "%s", msg)
	}
	host, port, err := net.SplitHostPort(s.Address)
	if err != nil || host == "" {
		r.problem("upkeep_server.address", "%q isn't a host and a port, such as %s:8443", s.Address, s.Name)
		return
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		r.problem("upkeep_server.address", "%q has no valid port; the Upkeep server listens on 8443", s.Address)
	}
}

func checkTLS(c *Config, f Files, r *Report) {
	files := []struct {
		field, path string
		k           kind
	}{
		{"tls.ca", c.TLS.CA, readable},
		{"tls.cert", c.TLS.Cert, readable},
		{"tls.key", c.TLS.Key, private},
		{"tls.crl", c.TLS.CRL, readable},
	}
	for _, t := range files {
		if !filepath.IsAbs(t.path) {
			r.problem(t.field, "%q isn't an absolute path", t.path)
			continue
		}
		err := f.trusted(t.path, t.k)
		switch {
		case errors.Is(err, errNotExist):
			// The agent still runs jobs from the local socket without them; it can't connect until they are there.
			r.warn(t.field, "%v; the agent won't connect to the Upkeep server until it does", err)
		case err != nil:
			r.problem(t.field, "%v", err)
		}
	}
}

func checkPositive(r *Report, field string, d Duration) {
	if d.Duration <= 0 {
		r.problem(field, "must be longer than 0")
	}
}

func checkRetry(r *Report, field string, rt Retry) {
	if rt.RetryEvery.Duration < time.Second {
		r.problem(field+".retry_every", "%s is too short; retry at most once a second", rt.RetryEvery)
	}
	if rt.GiveUpAfter.Duration < rt.RetryEvery.Duration {
		r.problem(field+".give_up_after", "%s is shorter than retry_every, %s", rt.GiveUpAfter, rt.RetryEvery)
	}
}

func checkJobs(c *Config, f Files, r *Report) {
	if len(c.Jobs) == 0 {
		r.problem("jobs", "no jobs; the Upkeep server could ask this agent for nothing")
		return
	}
	for _, name := range slices.Sorted(maps.Keys(c.Jobs)) {
		j := c.Jobs[name]
		field := "jobs." + name
		if !jobName.MatchString(name) {
			r.problem(field, "%q isn't a valid job name: a lower-case letter, then up to 62 lower-case letters, "+
				"digits and hyphens", name)
		}
		if j == nil {
			r.problem(field, "empty; a job has at least one of pre_check, run, reboot: always or post_check")
			continue
		}
		checkJob(c, f, r, field, j)
	}
}

func checkJob(c *Config, f Files, r *Report, field string, j *Job) {
	switch j.Reboot {
	case RebootNever, RebootIfRequested, RebootAlways:
	default:
		r.problem(field+".reboot", "%q isn't known; use never, if_requested or always", j.Reboot)
	}
	if len(j.PreCheck) == 0 && len(j.Run) == 0 && len(j.PostCheck) == 0 && j.Reboot != RebootAlways {
		r.problem(field, "does nothing; a job has at least one of pre_check, run, reboot: always or post_check")
	}
	if len(j.Drain) > 0 && len(j.Undrain) == 0 {
		r.problem(field+".undrain", "missing; a job that drains the machine must put it back in service")
	}
	if len(j.Undrain) > 0 && len(j.Drain) == 0 {
		r.problem(field+".drain", "missing; undrain only runs after drain")
	}
	if !j.Disruptive {
		if len(j.Drain) > 0 {
			r.problem(field+".drain", "needs disruptive: true; taking the machine out of service is disruptive")
		}
		if j.Reboot == RebootIfRequested || j.Reboot == RebootAlways {
			r.problem(field+".reboot", "needs disruptive: true; a reboot is disruptive")
		}
	}
	if j.Reboot == RebootIfRequested && len(j.Run) == 0 {
		r.problem(field+".reboot", "if_requested needs a run command; only run can ask for a reboot, by exiting 10")
	}
	checkPositive(r, field+".timeout", j.Timeout)
	checkPositive(r, field+".drain_timeout", j.DrainTimeout)
	if j.PostCheckRetry != nil {
		checkRetry(r, field+".post_check_retry", *j.PostCheckRetry)
	}
	for i, cmd := range j.PreCheck {
		checkCommand(f, r, fmt.Sprintf("%s.pre_check[%d]", field, i), cmd, false)
	}
	checkOptional(f, r, field+".drain", j.Drain)
	checkOptional(f, r, field+".run", j.Run)
	checkOptional(f, r, field+".undrain", j.Undrain)
	for i, cmd := range j.PostCheck {
		checkCommand(f, r, fmt.Sprintf("%s.post_check[%d]", field, i), cmd, false)
	}
}

func checkOptional(f Files, r *Report, field string, cmd Command) {
	if cmd != nil {
		checkCommand(f, r, field, cmd, false)
	}
}

// checkCommand checks one argv list. {peer} is allowed in the arguments of a peer check only.
func checkCommand(f Files, r *Report, field string, cmd Command, peer bool) {
	if len(cmd) == 0 {
		r.problem(field, "an empty command; give the program's absolute path, then its arguments")
		return
	}
	if len(cmd) > maxArgs {
		r.problem(field, "%d parts; a command has at most %d", len(cmd), maxArgs)
		return
	}
	for i, a := range cmd {
		if len(a) > maxArgLen {
			r.problem(field, "part %d is %d bytes long; at most %d", i, len(a), maxArgLen)
			return
		}
		if strings.ContainsRune(a, 0) {
			r.problem(field, "part %d has a NUL character", i)
			return
		}
		if strings.Contains(a, peerToken) && (!peer || i == 0) {
			if peer {
				r.problem(field, "%s can't be in the program's path, only in its arguments", peerToken)
			} else {
				r.problem(field, "%s is only replaced in group.peer_check", peerToken)
			}
			return
		}
	}
	prog := cmd[0]
	if !filepath.IsAbs(prog) || filepath.Clean(prog) != prog {
		r.problem(field, "%q isn't a clean absolute path; give the program's full path, such as "+
			"/usr/libexec/upkeep/checks/tcp", prog)
		return
	}
	if err := f.trusted(prog, executable); err != nil {
		r.programProblem(field, prog, err)
	}
}

func checkRebootLimit(c *Config, r *Report) {
	l := c.RebootLimit
	if l.MinUptime.Duration < 0 {
		r.problem("reboot_limit.min_uptime", "can't be negative")
	}
	checkPositive(r, "reboot_limit.boot_timeout", l.BootTimeout)
	if l.Window != "" {
		m := window.FindStringSubmatch(l.Window)
		if m == nil {
			r.problem("reboot_limit.window", "%q isn't a window; write it as 02:00-05:00, in local time", l.Window)
		} else if m[1] == m[3] && m[2] == m[4] {
			r.problem("reboot_limit.window", "%q starts and ends at the same time", l.Window)
		}
	}
}

func checkRuns(c *Config, r *Report) {
	if !filepath.IsAbs(c.Runs.Spool) {
		r.problem("runs.spool", "%q isn't an absolute path", c.Runs.Spool)
	}
	checkPositive(r, "runs.keep", c.Runs.Keep)
	if c.Runs.MaxOutput.Bytes < 64<<10 {
		r.problem("runs.max_output", "%s is too small; at least 64KB", c.Runs.MaxOutput)
	}
}

func checkPaths(c *Config, f Files, r *Report) {
	for _, p := range []struct{ field, path string }{
		{"paths.state", c.Paths.State},
		{"paths.log", c.Paths.Log},
		{"local_socket", c.LocalSocket},
	} {
		if !filepath.IsAbs(p.path) {
			r.problem(p.field, "%q isn't an absolute path", p.path)
		}
	}
	if t := c.Metrics.Textfile; t != "" {
		if !filepath.IsAbs(t) || !strings.HasSuffix(t, ".prom") {
			r.problem("metrics.textfile", "%q isn't an absolute path to a .prom file", t)
		} else if _, err := f.FS.Lstat(filepath.Dir(t)); errors.Is(err, fs.ErrNotExist) {
			r.warn("metrics.textfile", "%s doesn't exist; the agent's metrics won't reach node_exporter until it does",
				filepath.Dir(t))
		}
	}
}

func checkGroup(c *Config, f Files, r *Report) {
	g := c.Group
	if g == nil {
		return
	}
	if !groupName.MatchString(g.Name) {
		r.problem("group.name", "%q isn't a valid group name: a lower-case letter, then up to 62 lower-case "+
			"letters, digits and hyphens", g.Name)
	}
	if len(g.Members) < 2 {
		r.problem("group.members", "a group has at least two members; leave the group block out for a single agent")
	}
	seen := map[string]int{}
	for i, m := range g.Members {
		if msg := fqdnProblem(m); msg != "" {
			r.problem(fmt.Sprintf("group.members[%d]", i), "%s", msg)
		}
		seen[m]++
	}
	for _, m := range g.Members {
		if seen[m] > 1 {
			r.problem("group.members", "%s is listed %d times; each member once", m, seen[m])
			seen[m] = 0
		}
	}
	if c.AgentName != "" && !slices.Contains(g.Members, c.AgentName) {
		r.problem("group.members", "this agent, %s, isn't a member; every member's config has the same group block, "+
			"listing all of them", c.AgentName)
	}
	for i, cmd := range g.PeerCheck {
		checkCommand(f, r, fmt.Sprintf("group.peer_check[%d]", i), cmd, true)
	}
	for i, cmd := range g.SharedCheck {
		checkCommand(f, r, fmt.Sprintf("group.shared_check[%d]", i), cmd, false)
	}
}

// Hash is the hash of the group block that every member sends, so that members whose blocks differ are found.
// It is computed from the block's values, so it doesn't change with how the YAML is written.
func (g *Group) Hash() string {
	b, err := json.Marshal(g)
	if err != nil {
		panic(err) // strings and lists of strings always marshal
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
