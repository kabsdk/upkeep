package jobs

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/machines"
	"github.com/kabsdk/upkeep/internal/runner"
)

// What the API's example shows of an agent's refusal is what the agent says.
func TestGuideRefusal(t *testing.T) {
	m := newMachine(t)
	m.cfg = parsed(t, "app01.infra.example.com", "", "  patch: {steps: [{name: a, run: [/a]}]}\n")
	m.up()
	defer m.down()
	_, err := m.Start("nope", "ann", false, here)
	says, _ := json.Marshal(map[string]string{"error": strings.TrimPrefix(err.Error(), "refused: ")})
	if want := strings.Replace(string(says), ":", ": ", 1); !strings.Contains(guidetest.Shown(guidetest.Section(t, "api-examples")), want) {
		t.Errorf("the guide does not show %s", want)
	}
}

// The guide's chapter "Writing jobs" has its jobs and its tables from here: these tests read them out of the page, and play each row.

// jobsIn are the jobs that a section shows, each as it stands below jobs: in a config.
func jobsIn(t *testing.T, id string) (jobs []string) {
	t.Helper()
	for _, m := range regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindAllStringSubmatch(guidetest.Section(t, id), -1) {
		s := strings.TrimPrefix(guidetest.Shown(m[1]), "jobs:\n")
		if !strings.Contains(s, "steps:\n") {
			continue
		}
		if !regexp.MustCompile(`^  [a-z]`).MatchString(s) {
			t.Errorf("a job of section %s is not indented as it stands below jobs:", id)
		}
		jobs = append(jobs, s+"\n")
	}
	return jobs
}

func parsed(t *testing.T, name, group, jobs string) *agentconfig.Config {
	t.Helper()
	c, err := agentconfig.Parse([]byte("version: 1\nagent_name: " + name + "\nupkeep_server: {name: upkeep01.infra.example.com}\n" + group + "jobs:\n" + jobs))
	if err != nil {
		t.Fatalf("%v\n%s", err, jobs)
	}
	return c
}

const appGroup = `group:
  name: app
  members: [app01.infra.example.com, app02.infra.example.com]
  peer_check: [[/peer, "{peer}"]]
  shared_check: [[/shared]]
`

const bash = "/bin/bash"

// inOrder is a machine on which every program that c names is as it has to be.
type inOrder struct{ c *agentconfig.Config }

func (m inOrder) Lstat(name string) (fs.FileInfo, error) {
	mode := fs.ModeDir | 0o755
	if name == bash {
		mode = 0o755
	}
	runs := slices.Clone(m.c.Checks)
	for _, j := range m.c.Jobs {
		for _, s := range j.Steps {
			runs = append(runs, s.Run...)
		}
	}
	if g := m.c.Group; g != nil {
		runs = slices.Concat(runs, g.PeerCheck, g.SharedCheck)
	}
	if slices.ContainsFunc(runs, func(c agentconfig.Command) bool { return c[0] == name }) {
		mode = 0o755
	}
	return rootsFile{path.Base(name), mode}, nil
}
func (inOrder) Readlink(name string) (string, error) { return "", fs.ErrInvalid }
func (m inOrder) ReadHead(name string, n int) ([]byte, fs.FileInfo, error) {
	fi, err := m.Lstat(name)
	if name == bash {
		return []byte("\x7fELF"), fi, err
	}
	return []byte("#!" + bash + "\n"), fi, err
}

type rootsFile struct {
	name string
	mode fs.FileMode
}

func (f rootsFile) Name() string      { return f.name }
func (rootsFile) Size() int64         { return 0 }
func (f rootsFile) Mode() fs.FileMode { return f.mode }
func (rootsFile) ModTime() time.Time  { return time.Time{} }
func (f rootsFile) IsDir() bool       { return f.mode.IsDir() }
func (rootsFile) Sys() any            { return &syscall.Stat_t{} }

// Each job in the chapter can be used as it is, also in a group, and check-config has nothing to say about it.
func TestGuideJobs(t *testing.T) {
	for _, j := range []string{exampleJob(t), theJob(t, "out-of-service"), factsJob(t)} {
		for _, group := range []string{"", appGroup} {
			c := parsed(t, "app01.infra.example.com", group, j)
			r := agentconfig.Check(c, agentconfig.Files{FS: inOrder{c}, Top: "/"})
			for _, p := range slices.Concat(r.Problems, r.Warnings) {
				if strings.HasPrefix(p.Field, "jobs") {
					t.Errorf("in a group %t: %s: %s\n%s", group != "", p.Field, p.Msg, j)
				}
			}
		}
	}
}

// theJob is the only job that a section shows.
func theJob(t *testing.T, id string) string {
	t.Helper()
	jobs := jobsIn(t, id)
	if len(jobs) != 1 {
		t.Fatalf("section %s has %d jobs", id, len(jobs))
	}
	return jobs[0]
}

// exampleJob is the one that Getting started writes into the config, as it stands below jobs: there.
func exampleJob(t *testing.T) string {
	t.Helper()
	_, job, ok := strings.Cut(written(t)["/etc/upkeep/agent.yaml"], "\njobs:\n")
	if !ok {
		t.Fatal("the example's config has no jobs")
	}
	return job
}

// factsJob is the example's job with the two steps that the guide adds for facts, where it says that they belong.
func factsJob(t *testing.T) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)\n?(      - name: facts-before +# after pre-check\n.*?)      …\n(      - name: facts-after +# after post-check\n(?:        [^\n]*\n)+)`).
		FindStringSubmatch(guidetest.Shown(guidetest.Section(t, "facts")))
	before, after, ok := strings.Cut(exampleJob(t), "      - name: download\n")
	if m == nil || !ok || !strings.Contains(after, "- name: post-check") {
		t.Fatalf("it does not show the two steps, or the job has other steps: %q", m)
	}
	return before + m[1] + "      - name: download\n" + after + m[2]
}

// The limit that the guide shows is one for a job that runs every night: 24 hours, less the window's length.
func TestGuideRemoteLimit(t *testing.T) {
	jobs := jobsIn(t, "remote-limit")
	if len(jobs) != 0 { // its steps are left out
		t.Fatalf("it has %d whole jobs", len(jobs))
	}
	_, shown, _ := strings.Cut(guidetest.Shown(guidetest.Section(t, "remote-limit")), "jobs:\n")
	shown, _, ok := strings.Cut(shown, "steps:")
	if !ok {
		t.Fatal("it has no job")
	}
	l := parsed(t, "app01.infra.example.com", "", shown+"steps: [{name: a, run: [/a]}]\n").Jobs["patch"].RemoteLimit
	if l == nil {
		t.Fatal("the job has no limit")
	}
	day, open := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 0
	for m := range 24 * 60 {
		if l.WhyNot(day.Add(time.Duration(m)*time.Minute)) == "" {
			open++
		}
	}
	if want := 24*time.Hour - time.Duration(open)*time.Minute; l.MinInterval.Duration != want {
		t.Errorf("min_interval is %s, and the window leaves %s", l.MinInterval, want)
	}
}

// written is what the example has the reader write into files on app01: the whole config, and the three scripts.
func written(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	all, _, _ := guidetest.Console(t, "example-check", "example-patch", "example-job")
	for path, f := range all {
		mode := "0640"
		if strings.HasPrefix(f.Text, "#!") {
			mode = "0755"
		}
		if files[path] = f.Text; f.Mode != mode {
			t.Errorf("%s has mode %s", path, f.Mode)
		}
	}
	if len(files) != 4 {
		t.Fatalf("it has %d files: %q", len(files), slices.Sorted(maps.Keys(files)))
	}
	return files
}

func TestGuideExampleConfig(t *testing.T) {
	c, err := agentconfig.Parse([]byte(written(t)["/etc/upkeep/agent.yaml"]))
	if err != nil {
		t.Fatal(err)
	}
	r := agentconfig.Check(c, agentconfig.Files{FS: inOrder{c}, Top: "/"})
	for _, p := range slices.Concat(r.Problems, r.Warnings) {
		if strings.HasPrefix(p.Field, "jobs") { // the keys come in the next step
			t.Errorf("%s: %s", p.Field, p.Msg)
		}
	}
	var names []string
	for _, s := range c.Jobs["patch"].Steps {
		names = append(names, s.Name)
	}
	if n, says := len(names), strings.Join(names[:len(names)-1], ", ")+" and "+names[len(names)-1]; n != 5 || !strings.Contains(guidetest.Shown(guidetest.Section(t, "steps")), "The job of the example has five: "+says+".") {
		t.Errorf("Writing jobs does not say that it has %d: %s", n, says)
	}
}

// How it works shows the beginning of that job.
func TestGuideFirstLook(t *testing.T) {
	look, whole := parsed(t, "app01.infra.example.com", "", theJob(t, "a-job")).Jobs["patch"].Steps, parsed(t, "app01.infra.example.com", "", exampleJob(t)).Jobs["patch"].Steps
	if len(look) != 3 {
		t.Fatalf("it has %d steps", len(look))
	}
	for i, s := range look {
		if w := whole[i]; s.Name != w.Name || s.NeedsLease() != w.NeedsLease() || !reflect.DeepEqual(s.Run, w.Run) {
			t.Errorf("it has the step\n%+v\nand the example\n%+v", s, w)
		}
	}
}

// What the example says of its scripts' exit codes. 11 and 12 are of the one that downloads.
func TestGuideExampleExitCodes(t *testing.T) {
	want := map[string]struct {
		step, does string
		result     Result
		reboots    int
	}{
		"0":  {"patch", "Goes on with the next step", Succeeded, 0},
		"10": {"patch", "Goes on, and reboots in the step reboot", Succeeded, 1},
		"11": {"download", "Ends the run as nothing to do", NothingToDo, 0},
		"12": {"download", "Ends the run as deferred", Deferred, 0},
	}
	rows := guidetest.Table(t, "example-patch")[1:]
	if len(rows) != len(want) {
		t.Errorf("%d rows, and %d are played", len(rows), len(want))
	}
	for _, row := range rows {
		w := want[row[0]]
		if row[2] != w.does {
			t.Errorf("exit code %s: %q is not played", row[0], row[2])
			continue
		}
		synctest.Test(t, func(t *testing.T) {
			m := newMachine(t)
			m.cfg, m.upFor = parsed(t, "app01.infra.example.com", "", exampleJob(t)), 100*time.Hour
			code, _ := strconv.Atoi(row[0])
			m.cmds.exits = map[string][]int{w.step: {code}}
			m.up()
			defer m.down()
			id := m.start("patch")
			time.Sleep(time.Minute)
			if m.cmds.mu.Lock(); m.cmds.reboots != w.reboots {
				t.Errorf("exit code %d: %d reboots", code, m.cmds.reboots)
			}
			m.cmds.mu.Unlock()
			if w.reboots > 0 {
				m.boots(time.Minute)
			}
			m.Wait()
			if r := m.read(id); r.Result != w.result {
				t.Errorf("exit code %d: %s", code, r.Result)
			}
		})
	}
}

// The three scripts that a reader copies, with a curl and a dnf that end as each case says.
func TestGuideExampleScripts(t *testing.T) {
	files, dir := written(t), t.TempDir()
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("web-answers", files["/usr/libexec/upkeep/checks/web-answers"])
	write("dnf-download", files["/usr/libexec/upkeep/jobs/dnf-download"])
	write("dnf-patch", files["/usr/libexec/upkeep/jobs/dnf-patch"])
	write("curl", "#!/bin/bash\necho -n $code\nexit $curl\n")
	write("dnf", `#!/bin/bash
case "$*" in
  "needs-restarting --help") n=help;;
  "needs-restarting --reboothint") n=hint;;
  "--assumeyes --refresh --downloadonly upgrade") n=fetch;;
  "--quiet check-update") n=updates;;
  "--assumeyes upgrade") n=upgrade;;
  *) echo "nobody plays dnf $*"; exit 99;;
esac
echo $n >&2
exit ${!n:-0}
`)
	for _, c := range []struct {
		script, how string
		exit        int
		ran         string // which dnf
	}{
		{"web-answers", "code=200 curl=0", 0, ""},
		{"web-answers", "code=301 curl=0", 1, ""},
		{"web-answers", "code=503 curl=0", 1, ""},
		{"web-answers", "code=000 curl=7", 1, ""},  // nobody listens
		{"web-answers", "code=200 curl=18", 1, ""}, // the page breaks off
		{"dnf-download", "updates=100", 0, "help fetch updates"},
		{"dnf-download", "updates=0 hint=0", 11, "help fetch updates hint"},
		{"dnf-download", "updates=0 hint=1", 0, "help fetch updates hint"}, // a reboot is left to do
		{"dnf-download", "updates=1", 0, "help fetch updates"},             // and dnf-patch hears of it
		{"dnf-download", "fetch=1", 12, "help fetch"},
		{"dnf-download", "help=1", 1, "help"},
		{"dnf-patch", "", 0, "help upgrade hint"},
		{"dnf-patch", "hint=1", 10, "help upgrade hint"},
		{"dnf-patch", "hint=3", 3, "help upgrade hint"},
		{"dnf-patch", "upgrade=1", 1, "help upgrade"},
		{"dnf-patch", "help=1", 1, "help"},
	} {
		cmd := exec.CommandContext(t.Context(), filepath.Join(dir, c.script), "http://localhost/")
		cmd.Env = append(strings.Fields(c.how), "PATH="+dir+":/usr/bin:/bin")
		var ran strings.Builder
		cmd.Stderr = &ran
		out, _ := cmd.Output()
		if exit := cmd.ProcessState.ExitCode(); exit != c.exit || strings.Join(strings.Fields(ran.String()), " ") != c.ran {
			t.Errorf("%s with %s: exit code %d, not %d, and it ran %q\n%s", c.script, c.how, exit, c.exit, ran.String(), out)
		}
	}
}

// The guide's job for facts, and what each of its steps reports.
func TestGuideFacts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg, m.upFor = parsed(t, "app01.infra.example.com", "", factsJob(t)), 100*time.Hour
		m.cmds.facts = map[string]string{}
		var want []string
		for _, row := range guidetest.Table(t, "facts")[1:] {
			facts := strings.Fields(row[1])
			m.cmds.facts[row[0]] = strings.Join(facts, "\n")
			for _, f := range facts {
				want = append(want, row[0]+" "+f)
			}
		}
		if steps := m.cfg.Jobs["patch"].Steps; steps[len(steps)-1].Name != "facts-after" || steps[len(steps)-1].NeedsLease() {
			t.Errorf("the last step is %+v, and the guide says that the lease is over by then", steps[len(steps)-1])
		}
		m.up()
		defer m.down()
		id := m.start("patch")
		m.Wait()
		got := strings.Split(factsText(m.read(id).Facts), ", ")
		if slices.Sort(got); len(want) != 4 || !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Errorf("%q, want %q", got, want)
		}
	})
}

// balanced are app01 and app02 behind a load balancer, with the guide's job for them.
func balanced(t *testing.T, change func(job string) string) *network {
	t.Helper()
	job := theJob(t, "out-of-service")
	if change != nil {
		was := job
		if job = change(job); job == was {
			t.Fatal("the job has nothing to change")
		}
	}
	return both(t, job)
}

// both are app01 and app02 with a job of the guide.
func both(t *testing.T, job string) *network {
	t.Helper()
	n := &network{t: t, how: atOnce}
	for _, name := range []string{"app01.infra.example.com", "app02.infra.example.com"} {
		m := &member{machine: newMachine(t), name: name}
		m.cfg, m.upFor, m.machine.wire = parsed(t, name, appGroup, job), 100*time.Hour, wire{n, name}
		n.all = append(n.all, m)
	}
	for _, m := range n.all {
		m.machine.up()
	}
	return n
}

const (
	begins = "pre-check download peer app02 shared"
	closes = passes + passes + passes        // three in a row
	passes = " post-check post-check shared" // it has two commands too
	back   = " put-back put-back"            // it has two commands
	goes   = begins + " take-out drained patch" + back + closes
)

// How a run of the guide's job for a load balancer ends early, and what still runs then.
func TestGuideEndsEarly(t *testing.T) {
	const (
		before = "Before the first step with lease: true, no step has run that can change the machine, if you have marked them all. The run ends, and you can start the job again at any time."
		within = "From the first step with the lease to the last, the machine may be half changed. If a step fails, the agent is blocked."
		busy   = "Until its first step with the lease has begun, a run ends as Deferred if another member has the lease or does not answer."
		stops  = "Until the first step with the lease has begun, that stops the step at once, even while the run waits for the lease. The run ends as Aborted, which does not count as a failure."
		late   = "From then on the abort is refused, and the run goes on."
		code11 = "the run ends: Nothing to do"
		code12 = "the run ends: Deferred"
	)
	text := strings.Join(strings.Fields(guidetest.Shown(guidetest.Section(t, "early")+guidetest.Section(t, "exit-codes"))), " ")
	const next, all = " drained patch" + back + closes, back + closes
	abort := func(after time.Duration, refused string) func(*testing.T, *member, *member) {
		return func(t *testing.T, one, _ *member) {
			time.Sleep(after)
			if refused == "" {
				one.aborts(t)
				return
			}
			id, _ := one.Current()
			if err := one.Abort(t.Context(), id, "kabs"); err == nil || !strings.Contains(err.Error(), refused) {
				t.Errorf("the abort: %v", err)
			}
		}
	}
	for _, p := range []struct {
		name  string
		exits map[string][]int
		gone  string // the script that is missing
		do    func(t *testing.T, one, two *member)
		ran   string
		as    Result
		says  string // what of the guide this shows
	}{
		{name: "pre-check fails", exits: map[string][]int{"pre-check": {1}}, ran: "pre-check=1", as: Failed, says: before},
		{name: "download exits 11", exits: map[string][]int{"download": {11}}, ran: "pre-check download=11", as: NothingToDo, says: code11},
		{name: "download exits 12", exits: map[string][]int{"download": {12}}, ran: "pre-check download=12", as: Deferred, says: code12},
		{name: "aborted in download", do: abort(1500*time.Millisecond, ""), ran: "pre-check download stopped", as: Aborted, says: stops},
		{name: "app02 has the lease", do: func(_ *testing.T, _, two *member) { two.start("patch"); time.Sleep(5 * time.Second) }, ran: "pre-check download", as: Deferred, says: busy},
		{name: "take-out cannot be started", gone: "take-out", ran: begins, as: Failed},
		{name: "take-out fails", exits: map[string][]int{"take-out": {1}}, ran: begins + " take-out=1", as: Blocked, says: within},
		{name: "drained fails until its retry runs out", exits: map[string][]int{"drained": slices.Repeat([]int{1}, 99)}, ran: begins + " take-out" + strings.Repeat(" drained=1", 30), as: Blocked},
		{name: "drained exits 12", exits: map[string][]int{"drained": {12}}, ran: begins + " take-out drained=12" + next, as: Succeeded},
		{name: "patch fails", exits: map[string][]int{"patch": {1}}, ran: begins + " take-out drained patch=1", as: Blocked, says: within},
		{name: "patch exits 11", exits: map[string][]int{"patch": {11}}, ran: begins + " take-out drained patch=11" + all, as: Succeeded},
		{name: "aborted in take-out", do: abort(4500*time.Millisecond, "has begun its first step with the lease, take-out"), ran: begins + " take-out drained patch" + all, as: Succeeded, says: late},
	} {
		t.Run(p.name, func(t *testing.T) {
			if !strings.Contains(text, p.says) {
				t.Errorf("the guide does not say %q", p.says)
			}
			synctest.Test(t, func(t *testing.T) {
				n := balanced(t, nil)
				defer n.down()
				one, two := n.all[0], n.all[1]
				if one.cmds.gone = p.gone; p.exits != nil {
					one.cmds.exits = p.exits
				}
				first := p.name == "app02 has the lease"
				if first {
					p.do(t, one, two)
				}
				id := one.start("patch")
				if p.do != nil && !first {
					p.do(t, one, two)
				}
				one.Wait()
				if r := one.read(id); r.Result != p.as || one.cmds.steps() != p.ran {
					t.Errorf("%s, and it ran\n%s\nnot\n%s", r.Result, one.cmds.steps(), p.ran)
				}
				two.Wait()
			})
		})
	}
}

// A check that comes after the last step with the lease, as the guide warns: what becomes of the run, of the lease and of app02.
func TestGuideAfterTheLease(t *testing.T) {
	const job, mark = `  patch:
    steps:
      - name: pre-check
        run: [/usr/libexec/upkeep/checks/web-answers, "http://localhost/"]
      - name: download
        run: [/usr/libexec/upkeep/jobs/dnf-download]
      - name: patch
        lease: true
        run: [/usr/libexec/upkeep/jobs/dnf-patch]
      - name: post-check
        lease: false
        run: [/usr/libexec/upkeep/checks/web-answers, "http://localhost/"]
`, "        lease: false\n"
	unmarked := strings.Replace(job, mark, "", 1)
	const noCheck = "[patch]: is the last step with the lease."
	for job, want := range map[string][]string{job: {noCheck}, unmarked: {"[post-check]: runs after the lease is given back", noCheck}} {
		c := parsed(t, "app01.infra.example.com", appGroup, job)
		r := agentconfig.Check(c, agentconfig.Files{FS: inOrder{c}, Top: "/"})
		other := func(p agentconfig.Problem) bool { return !strings.HasPrefix(p.Field, "jobs") }
		about := slices.DeleteFunc(slices.Clone(r.Warnings), other)
		is := func(p agentconfig.Problem, w string) bool {
			return strings.HasPrefix(p.Field+": "+p.Msg, "jobs.patch.steps"+w)
		}
		if !slices.EqualFunc(about, want, is) || !slices.Equal(slices.DeleteFunc(slices.Clone(r.Problems), other), nil) {
			t.Errorf("check-config says %+v and %+v", r.Problems, about)
		}
	}
	// What the plays below show, but for the sentence on schedules, which internal/server has.
	guidetest.Says(t, "closing-check",
		"Once patch has passed, the lease is over, and app02 may go down, although nobody has checked app01 yet. If post-check then fails, the run has failed, but the agent on app01 is not blocked, "+
			"and there is nothing to resume. Only two things can still hold app02 back: its own peer check, if that notices what is wrong with app01, and a single schedule for both, which stops after a failure.",
		"It warns if that step does not look like a check, because it has no retry or is the only step with the lease.",
		"It also warns of a step that runs after the lease, until you write lease: false there, which says that you mean it so.")
	guidetest.Says(t, "early", "After the last step with the lease, the lease is over. If a step fails there, the run has failed, and the agent is not blocked:",
		"From the first step with the lease to the last, the machine may be half changed. If a step fails, the agent is blocked. It waits for a person, who repairs the machine and runs upkeep-agent resume.")
	plays := []struct {
		fails string
		as    Result
		ran   string
		other Result // app02's run, once that of app01 has ended
	}{
		{"", Succeeded, begins + " patch shared post-check", Succeeded},
		{"post-check", Failed, begins + " patch shared post-check=1", Succeeded},
		{"patch", Blocked, begins + " patch=1", Deferred},
	}
	for _, job := range []string{job, unmarked} { // the mark is only for check-config
		for _, p := range plays {
			t.Run(string(p.as), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					n := both(t, job)
					defer n.down()
					one, two := n.all[0], n.all[1]
					one.cmds.takes, one.cmds.exits[p.fails] = time.Minute, []int{1}
					patches := func(want Result) {
						t.Helper()
						id := two.start("patch")
						two.Wait()
						if r := two.read(id); r.Result != want {
							t.Errorf("app02: %s, want %s", r.Result, want)
						}
					}
					id := one.start("patch")
					if p.as != Blocked {
						for range 600 { // app01 is in its post-check then, for a minute
							if time.Sleep(time.Second); strings.Contains(one.cmds.steps(), "post-check") {
								break
							}
						}
						patches(Succeeded)
						if _, goesOn := one.Current(); !goesOn {
							t.Error("app02 did not get the lease before post-check had ended")
						}
					}
					one.Wait()
					if r := one.read(id); r.Result != p.as || one.cmds.steps() != p.ran || (one.Member().View().Mine != nil) != (p.as == Blocked) || (one.block() != nil) != (p.as == Blocked) {
						t.Errorf("app01: %s, it ran %s, and has the lease %+v and the block %+v", r.Result, one.cmds.steps(), one.Member().View().Mine, one.block())
					}
					patches(p.other)
					if p.as != Blocked {
						two.cmds.exits["peer app01"] = []int{1}
						patches(Deferred)
						_, err := one.Resume("ann as root", "", false, here)
						refuses(t, err, "the agent is not blocked, so there is nothing to go on with")
					}
				})
			})
		}
	}
}

// The two ways on from a patch that failed. A resume from post-check runs nothing else, so that has to notice a machine that nobody has put back.
func TestGuideWaysOn(t *testing.T) {
	text := guidetest.Shown(guidetest.Section(t, "out-of-service"))
	for _, c := range []struct{ command, from, ran string }{
		{"sudo upkeep-agent resume runs patch again", "", " peer app02 patch" + back + closes},
		{"sudo upkeep-agent resume --from-step put-back leaves out patch and reboot", "put-back", " peer app02" + back + closes},
		{"", "post-check", ""},
	} {
		if !strings.Contains(strings.Join(strings.Fields(text), " "), c.command) {
			t.Errorf("the guide does not say %q", c.command)
		}
		synctest.Test(t, func(t *testing.T) {
			n := balanced(t, nil)
			defer n.down()
			one := n.all[0]
			one.cmds.exits["patch"] = []int{1}
			one.start("patch")
			one.Wait()
			was := one.cmds.steps()
			if c.from != "post-check" {
				id := one.goOn(c.from)
				one.Wait()
				if r, ran := one.read(id), strings.TrimPrefix(one.cmds.steps(), was); r.Result != Succeeded || ran != c.ran {
					t.Errorf("--from-step %s: %s, and it ran\n%s\nnot\n%s", c.from, r.Result, ran, c.ran)
				}
				return
			}
			one.cmds.set(func(f *fakeCommands) {
				f.starts = func(c *fakeCommand) {
					if path.Base(c.Argv[0]) == "lb-serves" { // and its web server answers
						c.exit = exit(1)
					}
				}
			})
			id := one.goOn(c.from)
			one.Wait()
			if r := one.read(id); r.Result != Blocked || strings.Contains(one.cmds.steps(), "put-back") {
				t.Errorf("%s, and it ran %s", r.Result, one.cmds.steps())
			}
		})
	}
}

// What each exit code does, by where the command stands.
func TestGuideExitCodes(t *testing.T) {
	type place struct {
		step   string
		before []int                   // what the step's commands give before
		more   map[string][]int        // and those of others
		change func(job string) string // of the job
	}
	twoCommands := func(job string) string {
		return strings.Replace(job, "run: [/usr/libexec/upkeep/jobs/dnf-patch]", "run: [[/one], [/two]]", 1)
	}
	oneAfter := func(job string) string { return job + "\n      - name: after\n        run: [/after]" }
	places := map[string][]place{
		"In a step before the first one with the lease":     {{step: "pre-check"}, {step: "download"}},
		"In the first step with the lease, or a later step": {{step: "take-out"}, {step: "drained"}, {step: "patch"}, {step: "patch", change: twoCommands}, {step: "patch", before: []int{0}, change: twoCommands}, {step: "put-back"}, {step: "post-check"}, {step: "after", change: oneAfter}},
		"A group's peer check or shared check":              {{step: "peer app02"}, {step: "shared"}},
	}
	rows := guidetest.Table(t, "exit-codes")
	if len(rows)-1 != len(places) {
		t.Errorf("%d rows, and %d are played", len(rows)-1, len(places))
	}
	codes := map[string][]int{"0": {0}, "10": {10}, "11": {11}, "12": {12}, "Any other": {1, 13, timedOut, killed}}
	play := func(t *testing.T, p place, code int) (r Run, ran []string, rebooted bool) {
		synctest.Test(t, func(t *testing.T) {
			n := balanced(t, p.change)
			defer n.down()
			one := n.all[0]
			one.cmds.exits = map[string][]int{}
			maps.Copy(one.cmds.exits, p.more)
			one.cmds.exits[p.step] = append(slices.Clone(p.before), code)
			id, over := one.start("patch"), make(chan struct{})
			go func() {
				defer close(over)
				time.Sleep(time.Minute)
				one.cmds.mu.Lock()
				rebooted = one.cmds.reboots > 0
				one.cmds.mu.Unlock()
				if rebooted {
					one.boots(time.Minute)
				}
			}()
			<-over
			one.Wait()
			r, ran = one.read(id), strings.Split(strings.ReplaceAll(one.cmds.steps(), "peer app02", "peer-app02"), " ")
		})
		return r, ran, rebooted
	}
	times := func(ran []string, step string) (n int) {
		for _, x := range ran {
			if x, _, _ = strings.Cut(x, "="); x == strings.ReplaceAll(step, " ", "-") {
				n++
			}
		}
		return n
	}
	for _, row := range rows[1:] {
		for _, p := range places[row[0]] {
			well, ranWell, _ := play(t, p, 0)
			for i, col := range rows[0][1:] {
				for _, code := range codes[col] {
					r, ran, rebooted := play(t, p, code)
					again := times(ran, p.step) > times(ranWell, p.step)
					what, more, _ := strings.Cut(row[i+1], ", ")
					ok := false
					switch what, ends, _ := strings.Cut(what, ": "); what {
					case "goes on", "passes":
						if asked := rebooted || r.RebootBy == p.step; asked {
							ok = more == "a reboot is needed" && !again && (r.Result == well.Result || r.Result == RebootPending)
						} else {
							ok = more == "" && r.Result == well.Result && slices.Equal(names(ran), names(ranWell))
						}
					case "the run ends":
						ok = strings.EqualFold(string(r.Result), ends) && !slices.Contains(ran[slices.IndexFunc(ran, func(x string) bool { return strings.HasSuffix(x, "="+col) })+1:], "patch")
					case "fails":
						ok = again || r.Result == Failed || r.Result == Blocked || strings.HasPrefix(row[0], "A group's") && r.Result == Deferred
					}
					if !ok {
						t.Errorf("%s, in %s, exit %d: %q is not so. %s, by %q, after\n%s", row[0], p.step, code, row[i+1], r.Result, r.RebootBy, strings.Join(ran, " "))
					}
				}
			}
		}
	}
}

// names are the steps that ran, without how they ended.
func names(ran []string) (all []string) {
	for _, x := range ran {
		x, _, _ = strings.Cut(x, "=")
		all = append(all, x)
	}
	return all
}

// When the tries of the last step with the lease begin, and how its passes are counted.
func TestGuideTries(t *testing.T) {
	rows := guidetest.Table(t, "retry")
	for col := 1; col < len(rows[0]); col++ {
		t.Run(rows[0][col], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := balanced(t, nil)
				defer n.down()
				one := n.all[0]
				one.cmds.takes = 100 * time.Millisecond
				var want []string
				for _, row := range rows[1:] {
					if row[col] == "" {
						break
					}
					result, count, _ := strings.Cut(row[col], ", ")
					one.cmds.exits["post-check"] = append(one.cmds.exits["post-check"], map[string][]int{"fails": {1}, "passes": {0, 0}}[result]...)
					want = append(want, row[0]+" "+result)
					if count != "" && count != "and the lease is over" {
						want = append(want, count)
					}
				}
				id := one.start("patch")
				one.Wait()
				var from time.Time
				var got []string
				counts := regexp.MustCompile(`passed (\d of \d) times`).FindAllStringSubmatch(one.told(), -1)
				for _, c := range one.cmds.all {
					if c.name != "post-check" || c.exit.Code == 0 && path.Base(c.Argv[0]) != "lb-serves" {
						continue // a try passes with its second command
					}
					began := c.ends.Add(-one.cmds.takes)
					if from.IsZero() {
						from = began
					}
					at := time.Unix(0, 0).UTC().Add(began.Sub(from).Round(10 * time.Second)).Format("4:05")
					if c.exit.Code != 0 {
						got = append(got, at+" fails")
						continue
					}
					if got = append(got, at+" passes"); len(counts) > 0 {
						got, counts = append(got, counts[0][1]), counts[1:]
					}
				}
				if r := one.read(id); r.Result != Succeeded || !slices.Equal(got, want) || one.Member().View().Mine != nil {
					t.Errorf("%s: %q\nwant %q", r.Result, got, want)
				}
			})
		})
	}
}

// apps are the two members of the guide's group, with the example's job, the block group that a section shows, and the list of machines.
func apps(t *testing.T, id string) []*agentconfig.Config {
	t.Helper()
	list := machines.Read([]byte(guidetest.Shown(regexp.MustCompile(`(?s)<pre><code>(server .*?)</code></pre>`).FindStringSubmatch(guidetest.Section(t, "machines"))[1])))
	if len(list.Bad)+len(list.Odd) > 0 || len(list.Servers) != 1 || len(list.Agents) != 2 {
		t.Fatalf("the guide's list of machines: %+v", list)
	}
	block := regexp.MustCompile(`(?s)<pre><code>(group:.*?)</code></pre>`).FindStringSubmatch(guidetest.Section(t, id))
	conf := written(t)["/etc/upkeep/agent.yaml"]
	if block == nil || strings.Count(conf, "\njobs:\n") != 1 {
		t.Fatalf("section %s has no block group, or the example no jobs", id)
	}
	conf = strings.Replace(conf, "\njobs:\n", "\n"+guidetest.Shown(block[1])+"\njobs:\n", 1)
	var configs []*agentconfig.Config
	for _, name := range []string{"app01.infra.example.com", "app02.infra.example.com"} {
		const own = "agent_name: app01.infra.example.com\n" // all that differs, as the text says
		if strings.Count(conf, own) != 1 {
			t.Fatal("its agent_name is not app01's")
		}
		c, err := agentconfig.Parse([]byte(strings.Replace(conf, own, "agent_name: "+name+"\n", 1)))
		if err != nil {
			t.Fatal(err)
		}
		c.Keys = map[string]keys.Hash{}
		for name, m := range list.Agents {
			c.Keys[name] = *m.Key
		}
		configs = append(configs, c)
	}
	return configs
}

// Getting started has the block without a shared check, and the chapter on groups with one.
func TestGuideGroup(t *testing.T) {
	for _, id := range []string{"first-group", "group-config"} {
		t.Run(id, func(t *testing.T) { groupIsRight(t, id) })
	}
}

func groupIsRight(t *testing.T, id string) {
	configs := apps(t, id)
	for _, c := range configs {
		r := agentconfig.Check(c, agentconfig.Files{FS: inOrder{c}, Top: "/"})
		for _, p := range slices.Concat(r.Problems, r.Warnings) {
			if strings.HasPrefix(p.Field, "jobs") || strings.HasPrefix(p.Field, "group") {
				t.Errorf("%s: %s: %s", c.AgentName, p.Field, p.Msg)
			}
		}
	}
	if configs[0].GroupHash() != configs[1].GroupHash() {
		t.Error("the members' blocks differ")
	}
	if hash := "hash " + configs[0].GroupHash()[:12]; !strings.Contains(guidetest.Shown(guidetest.Section(t, id)), hash) {
		t.Errorf("check-config prints %q", hash)
	}
}

// Only a last step that looks like a check goes on without the other member, and only if its name is given.
func TestGuideResumesAlone(t *testing.T) {
	guidetest.Says(t, "recover", "Named like this, a last step that only looks runs without asking for the lease, and without checking app02. "+
		"The agent takes it for such a step if it has a retry and is not the only step with the lease.")
	guidetest.Says(t, "closing-check", "Such a step may change the machine, so even resume --from-step with its name asks the other members first.")
	for name, c := range map[string]struct {
		change func(steps []*agentconfig.Step) []*agentconfig.Step
		from   string
		alone  bool
	}{
		"named":         {nil, "post-check", true},
		"not named":     {nil, "", false},
		"another step":  {nil, "reboot", false},
		"without retry": {func(s []*agentconfig.Step) []*agentconfig.Step { s[len(s)-1].Retry = nil; return s }, "post-check", false},
		"the only one":  {func(s []*agentconfig.Step) []*agentconfig.Step { return append(s[:2:2], s[len(s)-1]) }, "post-check", false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newNight(t)
				defer n.down()
				one, two := n.all[0], n.all[1]
				if j := one.cfg.Jobs["patch"]; c.change != nil {
					j.Steps = c.change(j.Steps)
				}
				one.cmds.exits["post-check"] = slices.Repeat([]int{1}, 99)
				one.start("patch")
				one.Wait()
				if one.block() == nil {
					t.Fatal("app01 is not blocked")
				}
				one.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = nil })
				n.set(func(n *network) { n.cut = two.name })
				one.goOn(c.from)
				one.Wait()
				if alone := one.block() == nil; alone != c.alone {
					t.Errorf("it went on without app02: %t\n%s", alone, one.told())
				}
			})
		})
	}
}

// Which runs a person can abort once a step with the lease could have begun, as the guide says it.
func TestGuideAborts(t *testing.T) {
	guidetest.Says(t, "early", "In a job without the lease, such as a backup, an abort works in every step.", "A run that goes on after a block cannot be aborted at all.")
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg = parsed(t, "app01.infra.example.com", "", "  backup: {steps: [{name: dump, run: [/dump]}, {name: copy, run: [/copy]}]}\n"+exampleJob(t))
		m.up()
		defer m.down()
		id := m.start("backup")
		time.Sleep(1500 * time.Millisecond)
		if err := m.Abort(t.Context(), id, "ann"); err != nil || m.cmds.steps() != "dump copy stopped" {
			t.Errorf("a backup in its second step: %v, %s", err, m.cmds.steps())
		}
		m.Wait()

		m.cmds.exits = map[string][]int{"patch": {1}}
		m.start("patch")
		m.Wait()
		id, err := m.Resume("root", "", false, here)
		if err != nil {
			t.Fatal(err)
		}
		refuses(t, m.Abort(t.Context(), id, "ann"), "goes on with patch #1, which had blocked the agent")
		m.Wait()
	})
}

// What the commands for the lease print in the guide, but for the times, the runs' numbers and the output of the checks.
func TestGuideByHand(t *testing.T) {
	number := regexp.MustCompile(`#\d+`)
	for id, group := range map[string]string{"first-lease": "first-group", "by-hand": "group-config"} {
		t.Run(id, func(t *testing.T) {
			var shown []string
			for _, pre := range regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindAllStringSubmatch(guidetest.Section(t, id), -1) {
				for _, l := range strings.Split(guidetest.Shown(pre[1]), "\n") {
					if l = regexp.MustCompile(`^\d\d:\d\d:\d\d `).ReplaceAllString(l, ""); !strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "http") && !strings.Contains(l, "$ /usr/") {
						shown = append(shown, number.ReplaceAllString(l, "#1"))
					}
				}
			}
			synctest.Test(t, func(t *testing.T) {
				n := &network{t: t, how: atOnce}
				for _, c := range apps(t, group) {
					m := &member{machine: newMachine(t), name: c.AgentName}
					m.cfg, m.machine.wire = c, wire{n, m.name}
					n.all = append(n.all, m)
				}
				for _, m := range n.all {
					m.machine.up()
				}
				defer n.down()
				one := n.all[0]
				var says []string
				for _, by := range []struct {
					command string
					does    func(string, func() bool) (runner.RunID, error)
				}{{"take", one.Take}, {"release", one.Release}} {
					says = append(says, "app01$ sudo upkeep-agent lease "+by.command)
					from := len(one.events)
					if _, err := by.does("ann as root", here); err != nil {
						t.Fatal(err)
					}
					one.Wait()
					for _, e := range one.events[from:] {
						switch {
						case e.Begins || e.Result != "":
							says = append(says, "lease #1 "+e.Text)
						case !strings.Contains(e.Text, " printed nothing, "): // the guide's checks print something
							says = append(says, e.Text)
						}
					}
				}
				for i, l := range shown {
					if short, cut := strings.CutSuffix(l, "…"); cut && i < len(says) && strings.HasPrefix(says[i], short) {
						shown[i] = says[i]
					}
				}
				guidetest.Same(t, shown, says)
			})
		})
	}
}

// night writes down what app01 and app02 do, in the words of the guide's pictures.
type night struct {
	*network
	mu    sync.Mutex
	lines []line
	sent  map[string]bool // each message once: some are sent again until they are answered
}

type line struct {
	at   time.Time
	text string
}

func short(name string) string { s, _, _ := strings.Cut(name, "."); return s }

func (n *night) add(text string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.lines = append(n.lines, line{time.Now(), text})
}

func newNight(t *testing.T) *night {
	n := &night{network: &network{t: t}, sent: map[string]bool{}}
	n.how = func(m lease.Message) []time.Duration {
		what, id := string(m.Kind), m.Lease.ID
		switch {
		case m.Kind == lease.Ask && len(m.Instead) > 0:
			what = "do I still have the lease?"
		case m.Kind == lease.Ask:
			what = "may I have the lease?"
		case m.Kind == lease.Over:
			what, id = "the lease is over", m.Lease.Run.String() // it had another ID before the boot, and that one is over too
		}
		if id = what + m.From + id; !n.sent[id] {
			n.sent[id] = true
			n.add(short(m.From) + " > " + short(m.To) + ": " + what)
		}
		return atOnce(m)
	}
	for _, c := range apps(t, "group-config") {
		m := &member{machine: newMachine(t), name: c.AgentName}
		m.cfg, m.upFor, m.machine.wire = c, 100*time.Hour, wire{n.network, m.name}
		m.cmds.starts = func(c *fakeCommand) {
			switch {
			case c == nil:
				n.add(short(m.name) + ": reboot")
			case c.Peer != "":
				n.add(short(m.name) + " > " + short(c.Peer) + " directly: peer check")
			case c.exit.Code == 1:
				n.add(short(m.name) + ": " + c.name + " fails")
			default:
				n.add(short(m.name) + ": " + c.name)
			}
		}
		n.all = append(n.all, m)
	}
	for _, m := range n.all {
		m.machine.up()
	}
	return n
}

// patches starts patch, which asks for a reboot if it is to, and waits until it has ended.
func (n *night) patches(m *member, reboot bool, as Result) {
	n.t.Helper()
	n.add("Upkeep server > " + short(m.name) + ": start patch")
	if reboot {
		m.cmds.exits["patch"] = []int{10}
	}
	id := m.start("patch")
	if reboot {
		m.untilAsked(1)
		m.boots(time.Minute)
	}
	m.Wait()
	r := m.read(id)
	if r.Result != as {
		n.t.Fatalf("%s: %s", r.Result, r.reason())
	}
	n.add(short(m.name) + " > Upkeep server: patch " + map[Result]string{Succeeded: "succeeded", Blocked: "failed: blocked"}[as])
}

// said is what a member did, from one of the lines on and without those that are not about it. What is one box in a picture is one line, and a line begins with * while it
// had the lease.
func (n *night) said(m *member, from int, but string) string {
	m.seen.mu.Lock()
	defer m.seen.mu.Unlock()
	var b strings.Builder
	left, held := m.seen.events, false
	for _, l := range n.lines[from:] {
		if but != "" && regexp.MustCompile(but).MatchString(l.text) {
			continue
		}
		over := false
		for len(left) > 0 && !left[0].At.After(l.at) {
			if left[0].Lease == link.LeaseTaken && !left[0].At.Before(n.lines[from].at) {
				held = true
				b.WriteString("* has the lease\n")
			}
			over = over || left[0].Lease == link.LeaseOver
			left = left[1:]
		}
		if held && !strings.HasSuffix(l.text, "patch succeeded") { // the server hears of the end after the others
			b.WriteString("* ")
		}
		b.WriteString(l.text + "\n")
		held = held && !over
	}
	s, me := b.String(), short(m.name)
	for _, r := range [][2]string{
		{`ME: pre-check\n`, "ME: pre-check passes\n"},
		{`(?:\* ME: post-check\n\* ME: shared\n){3}`, "* ME: post-check and shared check pass, three times in a row\n"},
		{`(?:\* ME: post-check fails\n)+`, "* ME: post-check fails, until its retry runs out\n"},
		{`ME: shared\n`, "ME: shared check passes\n"},
	} {
		s = regexp.MustCompile(strings.ReplaceAll(r[0], "ME", me)).ReplaceAllString(s, strings.ReplaceAll(r[1], "ME", me))
	}
	return s
}

// A normal night goes as its picture says.
func TestGuideNormalNight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNight(t)
		defer n.down()
		n.patches(n.all[0], true, Succeeded)
		first := n.said(n.all[0], 0, "")
		half := len(n.lines)
		n.patches(n.all[1], true, Succeeded)
		second := n.said(n.all[1], half, "")
		if got := strings.NewReplacer("app01", "app02", "app02", "app01").Replace(second); got != first {
			t.Errorf("app02 does\n%s\nand app01\n%s", second, first)
		}
		first = strings.Replace(strings.Replace(first, "peer check\n", "peer check: does it serve?\n", 1), "peer check\n", "peer check again\n", 1)
		got := first + "Upkeep server > app02: start patch\napp02: the same, with app01 as the other member"
		guidetest.Same(t, strings.Split(got, "\n"), guidetest.Picture(t, "normal-night"))
	})
	if got, want := guidetest.Desc(t, "normal-night"), "The Upkeep server starts patch on app01. Its pre-check passes, and it downloads the updates. It asks app02 for the lease, through the server, and app02 says yes. "+
		"From here on app01 has the lease. app01 checks directly that app02 serves, and then that the shared address answers. It patches, checks app02 again, and reboots. "+
		"After the boot it asks app02 whether it still has the lease, and app02 says yes. The post-check and the shared check pass three times in a row. "+
		"app01 tells app02 that the lease is over, and the server that patch has succeeded. Then the server starts patch on app02."; got != want {
		t.Errorf("the picture is described as %q, and it goes %q", got, want)
	}
}

// What app01 does on the night of "A job has failed", and on the morning after it. TestGuideFailedNight in internal/server has the schedule.
func TestGuideFailedNight(t *testing.T) {
	const want = `* has the lease
* app01: patch, reboot
* app01: post-check fails, until its retry runs out
* app01 > Upkeep server: patch failed: blocked
* app01: you repair app01, and run sudo upkeep-agent resume
* app01 > app02: do I still have the lease?
* app02 > app01: yes
* app01 > app02 directly: peer check
* app01: post-check and shared check pass, three times in a row
* app01 > app02: the lease is over
app01 > Upkeep server: patch succeeded`
	synctest.Test(t, func(t *testing.T) {
		n := newNight(t)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.cmds.exits["post-check"] = slices.Repeat([]int{1}, 99)
		n.patches(one, true, Blocked)
		id := two.start("patch")
		two.Wait()
		if r := two.read(id); r.Result != Deferred {
			t.Errorf("app02: %s", r.Result)
		}
		time.Sleep(24 * time.Hour)
		one.has("for patch #1")
		guidetest.Says(t, "recover", "The agent is blocked. It keeps the lease until a person has looked at the machine, so no job can take app02 down.")
		one.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = nil })
		n.add("app01: you repair app01, and run sudo upkeep-agent resume")
		guidetest.Says(t, "recover", "In a group, the agent first asks every other member to confirm the lease, and runs the peer checks:")
		one.resumes("")
		n.add("app01 > Upkeep server: patch succeeded")

		got := n.said(one, 0, "^app02:|^app02 > app01: (open|may|the lease)|: no$")
		// What the picture of a normal night has is left out here.
		got = regexp.MustCompile(`(?s)^.*?(\* has the lease\n).*?\* app01: patch\n.*?\* app01: reboot\n.*?(\* app01: post-check fails)`).ReplaceAllString(got, "$1* app01: patch, reboot\n$2")
		guidetest.Same(t, strings.Split(strings.TrimSpace(got), "\n"), strings.Split(want, "\n"))
	})
}

// Each row of the table on the lease after a reboot, and what stands below it.
func TestGuideAfterABoot(t *testing.T) {
	type play struct {
		says string // in the guide
		is   string // what the agent does from its boot on
		size int
		away time.Duration
		do   func(*network, *member) runner.RunID // until the machine is down
	}
	silent := func(n *network) { n.set(func(n *network) { n.cut = n.all[1].name }) }
	late := "Somebody does not answer within a minute, and the machine was back within boot_timeout: The run goes on, with a warning, so an Upkeep server that is down " +
		"does not keep the machine out of service. The agent goes on asking. If it hears that another member has the lease, it starts no other command and is blocked"
	long := "Somebody does not answer, and the machine was away for longer, or its clock shows a time before the reboot: The run waits for them, for as long as boot_timeout. " +
		"Then the agent is blocked"
	restored := func(n *network, one *member) runner.RunID { // from a backup of when it had the lease, and another one has it by now
		id := one.rebooting("reboot")
		restore := one.keep()
		one.boots(time.Minute)
		one.Wait()
		n.all[1].cmds.takes = time.Hour
		n.all[1].start("k3s")
		time.Sleep(4*time.Hour + time.Minute)
		one.down()
		restore()
		return id
	}
	// The run asked for its reboot so long ago, or, if it is less than nothing, only asks for it later.
	asked := func(one *member, id runner.RunID, ago time.Duration) {
		r := one.read(id)
		r.Began = time.Now().Add(-ago)
		if err := durable.WriteJSON(one.runFile(id), r); err != nil {
			t.Fatal(err)
		}
	}
	plays := []play{
		{"Every member says yes: The run goes on at once", "goes on after 0s", 2, time.Minute, func(_ *network, one *member) runner.RunID {
			id := one.rebooting("reboot")
			one.down()
			return id
		}},
		{"Another member has the lease: The agent is blocked", "blocked after 0s", 2, time.Minute, restored},
		{late, "goes on after 1m0s, with a warning", 2, time.Minute, func(n *network, one *member) runner.RunID {
			id := one.rebooting("reboot")
			silent(n)
			one.down()
			return id
		}},
		{late, "goes on after 1m0s, with a warning; then blocked, after 1 command", 2, time.Second, func(n *network, one *member) runner.RunID {
			id := restored(n, one)
			asked(one, id, 5*time.Minute)
			silent(n)
			one.cmds.takes = time.Hour
			time.AfterFunc(2*time.Minute, func() { n.set(func(n *network) { n.cut = "" }) })
			return id
		}},
		{long, "blocked after 15m0s", 2, 16 * time.Minute, func(n *network, one *member) runner.RunID {
			id := one.rebooting("reboot")
			silent(n)
			one.down()
			return id
		}},
		{long, "blocked after 15m0s", 2, time.Minute, func(n *network, one *member) runner.RunID {
			id := one.rebooting("reboot")
			silent(n)
			one.down()
			asked(one, id, -time.Hour)
			return id
		}},
		{"In a group of three or more, another member has said yes to a third one, and has not heard that the third one's lease is over: The run waits for the third one, for as long as boot_timeout. If that lease is not over " +
			"by then, the agent is blocked", "blocked after 16m0s", 3, time.Minute, func(n *network, one *member) runner.RunID {
			id := one.rebooting("reboot")
			one.down()
			two := n.all[1]
			two.down()
			s := two.Member().View().State
			s.Notes = map[string]lease.Lease{n.all[2].name: {ID: "old", Run: runner.RunID{Job: "patch", Number: 1}, By: "root", Since: time.Now()}}
			if err := durable.WriteJSON(two.dir+"/lease.json", s); err != nil {
				t.Fatal(err)
			}
			two.up()
			n.set(func(n *network) { n.cut = n.all[2].name })
			return id
		}},
		{"A member whose block group is another one counts as one that does not answer.", "goes on after 1m0s, with a warning", 2, time.Minute, func(n *network, one *member) runner.RunID {
			id := one.rebooting("reboot")
			one.down()
			two := n.all[1]
			two.down()
			two.cfg.Group.SharedCheck = nil
			two.up()
			return id
		}},
		{"After a boot that the agent did not ask for, a run that had the lease never goes on: the agent is blocked.", "blocked after 0s", 2, time.Minute, func(_ *network, one *member) runner.RunID {
			id := one.start("k3s")
			time.Sleep(3500 * time.Millisecond) // it drains
			one.has("for k3s #1")
			one.down()
			return id
		}},
	}
	rows := map[string]bool{}
	for _, r := range guidetest.Table(t, "after-a-boot")[1:] {
		rows[strings.Join(r, ": ")] = true
	}
	_, below, _ := strings.Cut(guidetest.Section(t, "after-a-boot"), "</table>")
	below = strings.Join(strings.Fields(guidetest.Shown(below)), " ")
	for i, p := range plays {
		if !rows[p.says] && !strings.Contains(below, p.says) {
			t.Errorf("the guide does not say, or no longer: %s", p.says)
		}
		if i+1 == len(plays) || plays[i+1].says != p.says {
			delete(rows, p.says)
		}
		t.Run(p.is, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, p.size)
				defer n.down()
				one := n.all[0]
				id := p.do(n, one)
				time.Sleep(p.away)
				one.boot = "after"
				one.up()
				up := time.Now()
				var next time.Time
				more := 0
				one.cmds.set(func(f *fakeCommands) {
					f.starts = func(*fakeCommand) {
						if more++; next.IsZero() {
							next = time.Now()
						}
					}
				})
				one.Wait()
				r, got := one.read(id), "blocked after "+time.Since(up).Round(time.Second).String()
				if !next.IsZero() {
					got = "goes on after " + next.Sub(up).Round(time.Second).String()
					if slices.ContainsFunc(r.Steps, func(s StepRecord) bool { return s.Warning != "" }) {
						got += ", with a warning"
					}
					if r.Result == Blocked {
						got += fmt.Sprintf("; then blocked, after %d command", more)
					}
				}
				if got != p.is || (one.block() != nil) != strings.Contains(p.is, "blocked") {
					t.Errorf("it is %q, and the guide says: %s\n%s", got, p.says, r.reason())
				}
				for _, m := range n.all {
					m.Wait()
				}
			})
		})
	}
	for says := range rows {
		t.Errorf("nobody plays this row: %s", says)
	}
}

// The limits in the guide's sentences on a run are those of the code.
func TestGuideRunLimits(t *testing.T) {
	for _, n := range []struct{ section, says string }{
		{"early", fmt.Sprintf("the run stood still for more than %.0f minutes", maxHeldUp.Minutes())},
		{"facts", "A key matches " + strings.Trim(factKey.String(), "^$") + ","},
		{"facts", fmt.Sprintf("at most %d bytes. A run reports at most %d facts, and the same key of two steps is two. A command writes at most %d KiB", maxFactValue, maxFacts, maxFactsFile>>10)},
	} {
		guidetest.Says(t, n.section, n.says)
	}
}
