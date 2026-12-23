package agentconfig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
)

// Problem is one thing wrong with a config, at a field such as jobs.patch.run.
type Problem struct {
	Field string
	Msg   string
	Line  int // the line in the file, for problems found while reading the YAML; 0 when not known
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
	// Problems make the config unusable: the agent refuses to start with it, and the deployment doesn't install it.
	// check-config adds those of a config that takes out a member whose lease this machine noted, which the agent starts
	// with all the same (decision 43).
	Problems []Problem
	// Warnings don't stop the agent, but something needs attention, such as a certificate that isn't there yet.
	Warnings []Problem
	// NotRead is why the file couldn't be read at all, or nil.
	NotRead error
	// Sum is that of the file's contents: another one means that the file has changed.
	Sum [sha256.Size]byte
	// Identity is the machine's certificates and keys, the CA and the CRL, as they were read for the check.
	Identity Identity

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
			msg += fmt.Sprintf(" (and %d more %s of it)", p.more, plural(p.more))
		}
		r.Problems = append(r.Problems, Problem{Field: p.field, Msg: msg})
	}
	r.programs, r.order = nil, nil
}

// OK says whether the config can be used.
func (r *Report) OK() bool { return len(r.Problems) == 0 }

func (r *Report) problem(field, format string, a ...any) {
	r.Problems = append(r.Problems, Problem{Field: field, Msg: fmt.Sprintf(format, a...)})
}

func (r *Report) warn(field, format string, a ...any) {
	r.Warnings = append(r.Warnings, Problem{Field: field, Msg: fmt.Sprintf(format, a...)})
}

// CheckFile reads the config at path and checks it, with files checked as f says.
//
// The installed config can't be used if anybody but root could have written it, or can replace it. Of any other file
// only its owner and mode are looked at, and are a warning: a deployment tool checks a new config in a temporary directory of its
// own before it puts it in place.
func CheckFile(path string, f Files) *Report {
	r := &Report{}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	data, owner, err := f.ReadDraft(path)
	if err != nil {
		r.NotRead = err
		switch {
		case errors.Is(err, fs.ErrNotExist):
			r.problem("", "%s doesn't exist; the agent can't start without its config", show(path))
		case errors.Is(err, fs.ErrPermission):
			r.problem("", "%s can't be read as user %d; run this as root", show(path), os.Getuid())
		default:
			r.problem("", "%s: %v", show(path), err)
		}
		return r
	}
	r.Sum = sha256.Sum256(data)
	installed := path == installedPath
	if owner != nil {
		note := r.warn
		if installed {
			note = r.problem
		}
		note("", "%v; the agent refuses to start with a config that root doesn't own or that others can write", owner)
	} else if installed {
		if err := f.writableDir(filepath.Dir(path)); err != nil {
			r.problem("", "%v; whoever can write there can replace the config", about(filepath.Dir(path), err))
		}
	}
	return checkData(data, f, r)
}

// installedPath is the config that the agent uses: DefaultPath, or a test's.
var installedPath = DefaultPath

// CheckData checks a config given as its contents, such as the one a deployment's dry run would write. There is
// no file, so nothing about one is checked.
func CheckData(data []byte, f Files) *Report {
	r := &Report{}
	if len(data) > MaxSize {
		r.NotRead = fmt.Errorf("more than %d bytes", MaxSize)
		r.problem("", "the config is more than %d bytes; a config is at most %d", MaxSize, MaxSize)
		return r
	}
	return checkData(data, f, r)
}

func checkData(data []byte, f Files, r *Report) *Report {
	c, err := Parse(data)
	if err != nil {
		var pe *ParseError
		if errors.As(err, &pe) {
			r.Problems = append(r.Problems, pe.Problems...)
		} else {
			r.problem("", "%v", err)
		}
		return r
	}
	r.Config = c
	check(c, f, r)
	return r
}

// ReadDraft reads a config that isn't in place yet, as check-config does: at most MaxSize bytes of a regular file, such
// as the one that a deployment tool checks in a temporary directory of its own before it puts it in place. owner is what is wrong
// with the file itself, not with the directories above it: the program refuses that once the config is in place. It is of the
// same open file as the data, so another one that takes its name meanwhile changes nothing.
func (f Files) ReadDraft(path string) (data []byte, owner, err error) {
	data, fi, err := readHead(path, MaxSize+1, syscall.O_NOFOLLOW)
	if errors.Is(err, syscall.ELOOP) {
		if data, fi, err = readHead(path, MaxSize+1, 0); err == nil {
			owner = fmt.Errorf("%s is a symbolic link", show(path))
		}
	}
	switch {
	case err != nil:
		return nil, nil, err
	case len(data) > MaxSize:
		return nil, nil, fmt.Errorf("is more than %d bytes; a config is at most %d", MaxSize, MaxSize)
	case owner == nil:
		owner = f.checkFile(path, path, fi, readable)
	}
	return data, owner, nil
}

// Check checks a parsed config, with files checked as f says.
func Check(c *Config, f Files) *Report {
	r := &Report{Config: c}
	check(c, f, r)
	return r
}

var (
	jobName   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	stepName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	groupName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	dnsLabel  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	window    = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])-([01][0-9]|2[0-3]):([0-5][0-9])$`)
)

// Limits on a command, well above anything a real one needs.
const (
	maxArgs   = 64
	maxArgLen = 4096
	peerToken = "{peer}"
	// jobByHand is lease.JobByHand, the job of a lease that root takes to work on the machine.
	jobByHand = "lease"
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
	r.Identity = c.identity(f, r)
	checkBetween(r, "connection.keepalive", c.Connection.Keepalive, MinKeepalive, MaxWait)
	checkBetween(r, "connection.reconnect_min", c.Connection.ReconnectMin, MinReconnect, MaxWait)
	checkBetween(r, "connection.reconnect_max", c.Connection.ReconnectMax, MinReconnect, MaxWait)
	if c.Connection.ReconnectMax.Duration < c.Connection.ReconnectMin.Duration {
		r.problem("connection.reconnect_max", "%s is less than reconnect_min, %s", c.Connection.ReconnectMax,
			c.Connection.ReconnectMin)
	}
	checkPositive(r, "check_timeout", c.CheckTimeout)
	checkJobs(c, f, r)
	checkRebootLimit(c, r)
	checkRuns(c, r)
	checkGroup(c, f, r)
	checkPaths(c, f, r)
	checkUnitDirs(f, r)
	for i, cmd := range c.Checks {
		// Only anchors live here; the jobs that use them are checked. Still, nothing here may be malformed.
		if len(cmd) == 0 {
			r.problem(fmt.Sprintf("checks[%d]", i), "an empty command")
		}
	}
	r.flushPrograms()
}

// NameProblem says what is wrong with name as a machine's full, lower-case DNS name, or "".
func NameProblem(name string) string { return fqdnProblem(name) }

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
	if err != nil || host == "" || strings.ContainsFunc(host, unicode.IsSpace) {
		r.problem("upkeep_server.address", "%q isn't a host and a port, such as %s:8443", s.Address, s.Name)
		return
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		r.problem("upkeep_server.address", "%q has no valid port; the Upkeep server listens on 8443", s.Address)
	}
}

func checkPositive(r *Report, field string, d Duration) {
	switch {
	case d.Duration <= 0:
		r.problem(field, "must be longer than 0")
	case d.Duration < time.Millisecond: // the agent counts in those, so it would have no time at all
		r.problem(field, "must be at least 1ms")
	}
}

// The connection's timings, as upkeep-connect takes them. gRPC pings no more often than every 10 seconds, and the Upkeep
// server takes that.
const (
	MinKeepalive = 10 * time.Second
	MinReconnect = time.Second
	MaxWait      = time.Hour // for each of the three
)

func checkBetween(r *Report, field string, d Duration, least, most time.Duration) {
	if d.Duration < least || d.Duration > most {
		r.problem(field, "%s; it is from %s to %s", d, Duration{Duration: least}, Duration{Duration: most})
	}
}

// maxStable is how long a step may have to go on passing. It keeps a slip such as 1000h from holding up a group for weeks.
const maxStable = 24 * time.Hour

func checkRetry(r *Report, field string, rt Retry) {
	if rt.Every.Duration < time.Second {
		r.problem(field+".every", "%s is too short; try again at most once a second", rt.Every)
	}
	if rt.For.Duration < rt.Every.Duration {
		r.problem(field+".for", "%s is shorter than every, %s", rt.For, rt.Every)
	}
	if rt.Stable.Duration > maxStable {
		r.problem(field+".stable", "%s is too long; at most %s, because the whole group waits while a step has the lease", rt.Stable, Duration{Duration: maxStable})
	} else if rt.Passes() > 1 && rt.For.Duration < rt.Stable.Duration+rt.Every.Duration {
		r.warn(field+".for", "%s is too short to start the count again: once the step has passed, one failure may be final, because it has to "+
			"go on passing for %s, its stable. Make for longer, or stable shorter", rt.For, rt.Stable)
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
		if name == jobByHand {
			r.problem(field, "that name is taken: the runs of upkeep lease have it. Give the job another one")
		}
		if j == nil {
			r.problem(field, "empty; a job is a list of steps")
			continue
		}
		checkRemoteLimit(c, r, field+".remote_limit", j)
		checkJob(c, f, r, field, j)
	}
}

func checkRemoteLimit(c *Config, r *Report, field string, j *Job) {
	l := j.RemoteLimit
	if l == nil {
		return
	}
	if !j.RemoteAllowed() {
		r.problem(field, "has no effect beside remote: false, with which the Upkeep server can't start the job at all")
	}
	if l.Window == "" && l.MinInterval.Duration <= 0 {
		r.problem(field, "limits nothing, so the Upkeep server could start the job at any time. Give it a window, such as \"22:00-06:00\", or a "+
			"min_interval, such as 16h, or leave it out")
	}
	checkWindow(r, field+".window", l.Window)
	if w := c.RebootLimit.Window; window.MatchString(l.Window) && window.MatchString(w) && !overlap(l.Window, w) && slices.ContainsFunc(j.Steps, func(s *Step) bool { return s != nil && s.Reboot != "" }) {
		r.warn(field+".window", "%s doesn't overlap with reboot_limit.window, %s, so a run that the Upkeep server starts may never be allowed to "+
			"reboot the machine", l.Window, w)
	}
	// The agent goes by the runs that it still has.
	if l.MinInterval.Duration > c.Runs.Keep.Duration {
		r.problem(field+".min_interval", "%s is longer than runs.keep, %s, and after that the agent doesn't know any more when "+
			"the job ran", l.MinInterval, c.Runs.Keep)
	}
}

// checkWindow checks a window in the machine's local time, or none.
func checkWindow(r *Report, field, w string) {
	if w == "" {
		return
	}
	m := window.FindStringSubmatch(w)
	if m == nil {
		r.problem(field, "%q isn't a window; write it as 02:00-05:00, in local time", w)
	} else if m[1] == m[3] && m[2] == m[4] {
		r.problem(field, "%q starts and ends at the same time", w)
	}
}

// UndoNone is the undo of a step that leaves nothing to put back, such as a check.
const UndoNone = "none"

func checkJob(c *Config, f Files, r *Report, field string, j *Job) {
	if len(j.Steps) == 0 {
		r.problem(field, "no steps; a job is a list of steps, each with a name and run or reboot")
		return
	}
	names := map[string]int{} // each name's first step
	clash := false
	fields := make([]string, len(j.Steps))
	for i, s := range j.Steps {
		fields[i] = fmt.Sprintf("%s.steps[%d]", field, i)
		switch {
		case s == nil:
			r.problem(fields[i], "empty; a step has a name and run or reboot")
		case s.Name == "":
			r.problem(fields[i]+".name", "missing; the output, the UI and the log show the step by its name")
		case !stepName.MatchString(s.Name) || s.Name == UndoNone:
			r.problem(fields[i]+".name", "%q isn't a valid step name: a lower-case letter, then up to 31 lower-case "+
				"letters, digits and hyphens, and not none", s.Name)
		default:
			if _, ok := names[s.Name]; ok {
				r.problem(fields[i]+".name", "%s is the name of an earlier step too; each step has its own", s.Name)
				clash = true
				continue
			}
			names[s.Name] = i
			fields[i] = fmt.Sprintf("%s.steps[%s]", field, s.Name)
		}
	}
	if slices.Contains(j.Steps, nil) {
		return
	}
	for i, s := range j.Steps {
		checkStep(f, r, fields[i], s)
	}
	checkLease(c, r, fields, j)
	checkReboot(r, fields, j)
	if !clash { // an undo could mean either step
		checkUndo(r, fields, j, names)
	}
}

// checkStep checks what a step says by itself.
func checkStep(f Files, r *Report, field string, s *Step) {
	switch {
	case s.Run == nil && s.Reboot == "":
		r.problem(field, "does nothing; give it run, or reboot")
		return
	case s.Run != nil && s.Reboot != "":
		r.problem(field+".reboot", "a step runs commands or reboots, not both; make the reboot a step of its own")
		return
	case s.Reboot != "":
		switch s.Reboot {
		case RebootIfRequested, RebootAlways:
		default:
			r.problem(field+".reboot", "%q isn't known; use if_requested or always", s.Reboot)
		}
		if s.Timeout.IsSet() {
			r.problem(field+".timeout", "a reboot has none; reboot_limit.boot_timeout says how long it may take")
		}
		if s.Retry != nil {
			r.problem(field+".retry", "a reboot isn't tried again")
		}
		return
	}
	checkPositive(r, field+".timeout", s.Timeout)
	if s.Retry != nil {
		checkRetry(r, field+".retry", *s.Retry)
		if s.Timeout.Duration+s.Retry.Every.Duration > s.Retry.For.Duration && s.Retry.For.Duration >= s.Retry.Every.Duration {
			r.warn(field, "isn't tried again if it hangs: one try may take %s, its timeout, and retry starts none later than "+
				"%s after the step began. Give it a much shorter timeout, such as 2m for a check", s.Timeout, s.Retry.For)
		}
	}
	for i, cmd := range s.Run {
		at := field + ".run"
		if len(s.Run) > 1 {
			at = fmt.Sprintf("%s.run[%d]", field, i)
		}
		checkCommand(f, r, at, cmd, false)
	}
}

// checkLease refuses a step without the mark between two that have it: the agent takes the lease once, and holds it
// until the last step that needs it has passed. It warns where the mark looks forgotten: only the owner knows whether
// it is, and lease: false says that it isn't.
func checkLease(c *Config, r *Report, fields []string, j *Job) {
	from, to := j.LeaseSteps()
	for i := from; i < to; i++ {
		if s := j.Steps[i]; !s.NeedsLease() && s.Reboot == "" { // checkReboot tells about a reboot
			r.problem(fields[i]+".lease", "needs lease: true, as the steps before and after it have; the agent holds the "+
				"lease from the first to the last of them")
		}
	}
	asked := map[string]bool{} // the undo steps that the question about their step covers
	if c.Group != nil {
		for i, s := range j.Steps {
			if s.Undo == "" || s.Undo == UndoNone || s.Lease != nil {
				continue
			}
			asked[s.Undo] = true
			r.warn(fields[i], "has something to put back and runs without the lease. If it takes this machine out of "+
				"service, give it and %s lease: true, or two members can be out at once; if it doesn't, lease: false", s.Undo)
		}
	}
	if to == 0 {
		return
	}
	after := false
	for i := to; i < len(j.Steps); i++ {
		if s := j.Steps[i]; s.Lease == nil && s.Reboot == "" && !asked[s.Name] {
			after = true
			r.warn(fields[i], "runs after the lease is given back, when the next member may already go. If it checks this "+
				"machine or puts it back in service, give it lease: true; if it doesn't, lease: false")
		}
	}
	if j.ClosingCheck() >= 0 || after && c.Group == nil {
		return
	}
	msg := "nothing checks this machine before the lease is given back and the next member may go; let the last step " +
		"with the lease be a check, with retry"
	if last := j.Steps[to-1]; last.Reboot == "" && last.Retry == nil && to-1 != j.NoReturn() {
		msg = "is the last step with the lease, and decides whether the next member may go. If it is a check, give it " +
			"retry, such as {every: 30s, for: 1h}, and a timeout, such as 2m; otherwise put a check after it"
	}
	if c.Group != nil { // the agent runs the shared checks with that check
		r.problem(fields[to-1], "%s. A job of a group needs such a check", msg)
		return
	}
	r.warn(fields[to-1], "%s", msg)
}

func checkReboot(r *Report, fields []string, j *Job) {
	// Whether a step with run came before, one of those that needs the lease, and one that doesn't say; and the job's reboot.
	runs, needs, unsaid, first := false, false, false, -1
	for i, s := range j.Steps {
		if s.Reboot == "" {
			runs, needs, unsaid = true, needs || s.NeedsLease(), unsaid || s.Lease == nil
			continue
		}
		if !s.NeedsLease() {
			r.problem(fields[i]+".lease", "needs lease: true; a reboot takes the machine down")
		}
		switch {
		case s.Reboot != RebootIfRequested:
		case !runs:
			r.problem(fields[i]+".reboot", "if_requested needs an earlier step with run; only a command can ask for a "+
				"reboot, by exiting 10")
		case !needs && unsaid:
			r.warn(fields[i], "only steps without the lease can ask for this reboot. A step that changes the machine, "+
				"such as one that patches it, needs lease: true; one that only looks, lease: false")
		}
		if first >= 0 {
			r.problem(fields[i]+".reboot", "a job reboots at most once, and step %s does already", j.Steps[first].Name)
			continue
		}
		first = i
		if _, to := j.LeaseSteps(); i+1 < to-1 { // checkLease tells about the last step with the lease
			if next := j.Steps[i+1]; next.Reboot == "" && next.Retry == nil {
				r.warn(fields[i+1], "runs right after a reboot, when services may still be starting, and has one try; "+
					"give it retry, such as {every: 30s, for: 15m}, and a timeout, such as 2m")
			}
		}
	}
}

// checkUndo checks what puts things back when a run ends early.
func checkUndo(r *Report, fields []string, j *Job, names map[string]int) {
	final := j.NoReturn()
	for i, s := range j.Steps {
		if s.Undo == "" || (s.Undo == UndoNone && s.Reboot == "") {
			continue
		}
		field := fields[i] + ".undo"
		if s.Reboot != "" {
			r.problem(field, "a reboot can't be undone")
			continue
		}
		k, ok := names[s.Undo]
		switch {
		case !ok:
			r.problem(field, "this job has no step called %s%s", s.Undo, strings.Replace(
				suggest(s.Undo, slices.Sorted(maps.Keys(names))), "the keys here are", "its steps are", 1))
		case k <= i:
			r.problem(field, "%s has to be a later step; it runs in its own place too when the run doesn't end early",
				s.Undo)
		case j.Steps[k].Reboot != "":
			r.problem(field, "%s is a reboot; what puts things back is a step with run", s.Undo)
		case s.NeedsLease() && !j.Steps[k].NeedsLease() && slices.ContainsFunc(j.Steps[k:], func(s *Step) bool { return s.NeedsLease() }):
			// checkLease told that the undo step needs the mark
		case s.NeedsLease() && !j.Steps[k].NeedsLease():
			r.problem(field, "%s needs lease: true, as this step has; the lease is held until things are put back", s.Undo)
		case !s.NeedsLease() && j.Steps[k].NeedsLease():
			r.problem(field, "%s has lease: true and this step doesn't; the run could end early before it has the "+
				"lease", s.Undo)
		case s.NeedsLease() && final >= 0 && final < i:
			r.problem(field, "has no effect: step %s is the point of no return, because it has the lease and no undo. If %s "+
				"leaves nothing to put back, give it undo: none",
				j.Steps[final].Name, j.Steps[final].Name)
		}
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
		r.problem(field, "%s isn't a clean absolute path; give the program's full path, such as "+
			"/usr/libexec/upkeep/checks/tcp", show(prog))
		return
	}
	if msg := runsAnother(f, prog); msg != "" {
		r.problem(field, "%s %s", show(prog), msg)
		return
	}
	if err := f.trusted(prog, executable); err != nil {
		r.programProblem(field, prog, err)
	}
	for i, a := range cmd[1:] {
		first, rest, _ := strings.Cut(a, " ")
		option := i > 0 && strings.HasPrefix(cmd[i], "-") // a is its value, such as --rsh "/usr/bin/ssh -p 2222"
		switch {
		case option || !filepath.IsAbs(first) || filepath.Clean(first) != first || !f.program(first):
			if path, err := f.writableByOthers(a); err != nil {
				r.warn(field, "others than root can write or replace %s, which is an argument of %s: %v. If that program runs the file, or does "+
					"what it says, they decide what runs here as root. If it only reads data from it, leave it as it is", show(path), show(prog), err)
			}
		case strings.TrimSpace(rest) != "":
			r.problem(field, "%s is a command written as a string, and here it is only an argument of %s; to run both, "+
				"write a list of commands, each a list of its own: - [%s]", show(a), show(prog), listed(strings.Fields(a), nil))
		default:
			msg := ""
			if err := f.trusted(first, executable); err != nil {
				msg = fmt.Sprintf(". If %s runs it, it runs as root, and %v", show(prog), err)
			}
			r.warn(field, "%s is a program too, and here it is only an argument of %s; to run both, write a list of "+
				"commands, each a list of its own%s", show(a), show(prog), msg)
		}
	}
}

var (
	interpreter = regexp.MustCompile(`^(ba|da|a|z|k|mk|c|tc|fi|rba|pw)?sh(-?[0-9][0-9.]*)?(-static)?$|` +
		`^(platform-)?(python|pypy|perl|ruby|php|lua|luajit|tclsh|node|nodejs)(-?[0-9][0-9.]*t?)?(-dbg)?$|^[gmn]?awk$|` +
		`^(expect|Rscript|java)$`)
	launcher = regexp.MustCompile(`^(env|nice|ionice|chrt|taskset|numactl|timeout|time|nohup|setsid|stdbuf|sudo|run0|pkexec|doas|su|gosu|` +
		`runuser|setpriv|setarch|prlimit|chroot|fakeroot|nsenter|unshare|systemd-run|systemd-cat|systemd-inhibit|xargs|parallel|watch|` +
		`run-parts|strace|flock|busybox|toybox|ld-linux.*)$`)
)

// runsAnother says what is wrong with a program that runs another one, named in its arguments, or "". The agent checks
// the command's program, and nothing it would find in the arguments: [python3, /srv/x.py] would run a file that
// anybody may be able to write, and [sh, -c, ...] is a shell string.
//
// The list is of the usual ones. It is there to catch a mistake, not root, who can write any script. A script of the
// owner's that happens to have one of these names, such as a check called time, is not one of them. Whatever the program is,
// checkCommand warns if an argument is a file that others can write.
func runsAnother(f Files, prog string) string {
	names, real := []string{filepath.Base(prog)}, prog
	if p, _, err := f.resolve(prog, false); err == nil {
		real = p
		if n := filepath.Base(real); n != "busybox" && n != "toybox" { // there, the name given says what it does
			names = append(names, n)
		}
	}
	if head, _, err := f.FS.ReadHead(real, 2); err == nil && string(head) == "#!" && !systemDirs[filepath.Dir(real)] {
		return ""
	}
	for _, n := range names {
		switch {
		case interpreter.MatchString(n):
			return "runs whatever script it is given, and the agent can't check that. Give the script's own path as the " +
				"program: its #! line says what runs it, and the agent checks both"
		case launcher.MatchString(n):
			return "runs the program it is given, and the agent can't check that. Give that program's own path; the agent " +
				"sets the environment and the timeout"
		}
	}
	return ""
}

// systemDirs are where a distribution's own programs are.
var systemDirs = map[string]bool{"/usr/bin": true, "/usr/sbin": true, "/bin": true, "/sbin": true}

// checkUnitDirs checks the directories of the PATH every command gets, and its HOME. A script that runs dnf or systemctl
// by name looks it up on the PATH: a program put there would run as root instead. And many programs do what the files in
// HOME say.
func checkUnitDirs(f Files, r *Report) {
	if err := f.writableDir(UnitHome); err != nil {
		r.problem("", "%v; %s is every command's HOME, and programs read their settings there", about(UnitHome, err), UnitHome)
	}
	for _, dir := range filepath.SplitList(UnitPath) {
		if err := f.writableDir(dir); err != nil {
			r.problem("", "%v; %s is on the PATH every command gets, and a program put there would run as root in "+
				"place of the one a script names", about(dir, err), show(dir))
		}
	}
}

func checkRebootLimit(c *Config, r *Report) {
	l := c.RebootLimit
	if l.MinUptime.Duration < 0 {
		r.problem("reboot_limit.min_uptime", "can't be negative")
	}
	checkPositive(r, "reboot_limit.boot_timeout", l.BootTimeout)
	checkWindow(r, "reboot_limit.window", l.Window)
}

func checkRuns(c *Config, r *Report) {
	// The agent deletes what is older as soon as it starts, and m is easily taken for months.
	if c.Runs.Keep.Duration < 24*time.Hour {
		r.problem("runs.keep", "%s is too short; at least 1d", c.Runs.Keep)
	}
	if c.Runs.MaxOutput.Bytes < 64<<10 {
		r.problem("runs.max_output", "%s is too small; at least 64KB", c.Runs.MaxOutput)
	}
}

// checkPaths checks where the agent writes as root: its own directory, its socket and its metrics. Directories that
// exist must be root's and writable by root only; the rest the agent makes itself.
func checkPaths(c *Config, f Files, r *Report) {
	for _, dir := range []string{StateDir, RunsDir} {
		if err := f.writableDir(dir); err != nil {
			r.problem("", "%v; the agent keeps its files here, as root", about(dir, err))
			break // the other one says the same
		}
	}
	if err := f.writableFile(Socket, fs.ModeSocket); err != nil {
		r.problem("", "%v; the agent makes its socket here, as root", about(Socket, err))
	}
	t := c.Metrics.Textfile
	if t == "" {
		return
	}
	if !cleanPath(r, "metrics.textfile", t) {
		return
	}
	if !strings.HasSuffix(t, ".prom") {
		r.problem("metrics.textfile", "%s isn't a .prom file, which node_exporter reads", show(t))
		return
	}
	// node_exporter's directory may belong to another user: the agent only puts a new file in place of the old one there.
	// The directories above it may not, as MetricsDir says when the agent writes.
	dir := filepath.Dir(t)
	if _, err := f.FS.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		r.warn("metrics.textfile", "%s doesn't exist; the agent's metrics won't reach node_exporter until it does", show(dir))
	} else if real, err := f.MetricsDir(dir); err != nil {
		r.warn("metrics.textfile", "%v; the agent writes no metrics until that is repaired", about(t, err))
	} else if fi, err := f.FS.Lstat(filepath.Join(real, filepath.Base(t))); err == nil && fi.IsDir() {
		r.warn("metrics.textfile", "%s is a directory; the agent writes no metrics until it is gone", show(t))
	}
}

// cleanPath says whether p is a clean absolute path with no NUL, and notes a problem if it isn't.
func cleanPath(r *Report, field, p string) bool {
	switch {
	case strings.ContainsRune(p, 0):
		r.problem(field, "%s has a NUL character", show(p))
	case !filepath.IsAbs(p) || filepath.Clean(p) != p:
		r.problem(field, "%s isn't a clean absolute path, such as /var/lib/upkeep", show(p))
	default:
		return true
	}
	return false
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
	if g.PeerCheck == nil {
		r.warn("group.peer_check", "missing, so the agent takes this machine down without a look at whether the other members "+
			"serve. Give it a check of their service, with %s where the other member's name goes, or peer_check: [] if none can be made", peerToken)
	}
	for i, cmd := range g.PeerCheck {
		field := fmt.Sprintf("group.peer_check[%d]", i)
		checkCommand(f, r, field, cmd, true)
		if !slices.ContainsFunc(cmd, func(a string) bool { return strings.Contains(a, peerToken) }) {
			r.warn(field, "doesn't say which member it checks. Put %s where that member's name goes; a check of the service as a "+
				"whole goes in shared_check", peerToken)
		}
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

func plural(n int) string {
	if n == 1 {
		return "use"
	}
	return "uses"
}
