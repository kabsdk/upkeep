package jobs

import (
	"html"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
)

// The guide's chapter "Writing jobs" has its jobs and its tables from here: these tests read them out of the page, and play each row.

// guide is the HTML of one section of the guide.
func guide(t *testing.T, id string) string {
	t.Helper()
	b, err := os.ReadFile("../../website/index.html")
	if err != nil {
		t.Fatal(err)
	}
	_, s, ok := strings.Cut(string(b), `<div class="sub" id="`+id+`">`)
	if !ok {
		t.Fatalf("the guide has no section %s", id)
	}
	s, _, _ = strings.Cut(s, `<div class="sub"`)
	s, _, _ = strings.Cut(s, "</section>")
	return s
}

var tag = regexp.MustCompile(`<[^>]*>`)

func shown(s string) string { return html.UnescapeString(tag.ReplaceAllString(s, "")) }

// table is the first table of a section, with its first row, as a reader sees it.
func table(t *testing.T, id string) (rows [][]string) {
	t.Helper()
	s, _, _ := strings.Cut(guide(t, id), "</table>")
	for _, r := range regexp.MustCompile(`(?s)<tr>(.*?)</tr>`).FindAllStringSubmatch(s, -1) {
		var row []string
		for _, c := range regexp.MustCompile(`(?s)<t[hd]>(.*?)</t[hd]>`).FindAllStringSubmatch(r[1], -1) {
			row = append(row, strings.Join(strings.Fields(shown(strings.ReplaceAll(c[1], "<br>", " "))), " "))
		}
		rows = append(rows, row)
	}
	if len(rows) < 2 {
		t.Fatalf("section %s has no table", id)
	}
	return rows
}

// jobsIn are the jobs that a section shows, each as it stands below jobs: in a config.
func jobsIn(t *testing.T, id string) (jobs []string) {
	t.Helper()
	for _, m := range regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindAllStringSubmatch(guide(t, id), -1) {
		s := strings.TrimPrefix(shown(m[1]), "jobs:\n")
		if !strings.Contains(s, "steps:\n") {
			continue
		}
		if !regexp.MustCompile(`^  [a-z]`).MatchString(s) {
			t.Errorf("a job of section %s isn't indented as it stands below jobs:", id)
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

const dbGroup = `group:
  name: postgres
  members: [db01.infra.example.com, db02.infra.example.com]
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
	for _, j := range m.c.Jobs {
		for _, s := range j.Steps {
			if slices.ContainsFunc(s.Run, func(c agentconfig.Command) bool { return c[0] == name }) {
				mode = 0o755
			}
		}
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
	for id, n := range map[string]int{"steps": 3, "early": 1, "facts": 1} {
		jobs := jobsIn(t, id)
		if len(jobs) != n {
			t.Errorf("section %s has %d jobs, want %d", id, len(jobs), n)
		}
		for _, j := range jobs {
			for name, group := range map[string]string{"app01.infra.example.com": "", "db01.infra.example.com": dbGroup} {
				c := parsed(t, name, group, j)
				r := agentconfig.Check(c, agentconfig.Files{FS: inOrder{c}, Top: "/"})
				for _, p := range slices.Concat(r.Problems, r.Warnings) {
					if strings.HasPrefix(p.Field, "jobs") {
						t.Errorf("%s, on %s: %s: %s\n%s", id, name, p.Field, p.Msg, j)
					}
				}
				if p := c.Jobs["patch"]; p != nil && p.Steps[p.NoReturn()].Name != "patch" {
					t.Errorf("%s: the point of no return is %s", id, p.Steps[p.NoReturn()].Name)
				}
			}
		}
	}
}

// Which steps have the lease, and which column of a run's facts each step's go into.
func TestGuideFacts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.cfg, m.upFor = parsed(t, "app01.infra.example.com", "", jobsIn(t, "facts")[0]), 100*time.Hour
		m.cmds.facts = map[string]string{}
		want, steps := map[string]string{}, []string{}
		for _, row := range table(t, "facts")[1:] {
			lease, _, _ := strings.Cut(row[1], ",")
			for name := range strings.SplitSeq(row[0], ", ") {
				steps = append(steps, name+" "+lease)
			}
			if row[2] == "nothing" {
				continue
			}
			facts := strings.Fields(row[2])
			m.cmds.facts[row[0]], want[row[3]] = strings.Join(facts, "\n"), strings.Join(slices.Sorted(slices.Values(facts)), " ")
		}
		var is []string
		for _, s := range m.cfg.Jobs["patch"].Steps {
			is = append(is, s.Name+map[bool]string{true: " yes", false: " no"}[s.NeedsLease()])
		}
		if len(want) != 2 || !slices.Equal(steps, is) {
			t.Fatalf("%q, and the steps are %q, want %q", want, steps, is)
		}
		m.up()
		defer m.down()
		id := m.start("patch")
		m.Wait()
		r := m.read(id)
		for column, facts := range map[string]map[string]Fact{"Before": r.Facts.Before, "After": r.Facts.After} {
			var got []string
			for k, f := range facts {
				got = append(got, k+"="+f.Value)
			}
			if slices.Sort(got); strings.Join(got, " ") != want[column] {
				t.Errorf("%s: %q, want %q", column, got, want[column])
			}
		}
	})
}

// databases are db01 and db02 with the guide's job for them.
func databases(t *testing.T, change func(job string) string) *network {
	t.Helper()
	n, job := &network{t: t, how: atOnce}, jobsIn(t, "early")[0]
	if change != nil {
		was := job
		if job = change(job); job == was {
			t.Fatal("the job has nothing to change")
		}
	}
	for _, name := range []string{"db01.infra.example.com", "db02.infra.example.com"} {
		m := &member{machine: newMachine(t), name: name}
		m.cfg, m.upFor, m.machine.wire = parsed(t, name, dbGroup, job), 100*time.Hour, wire{n, name}
		n.all = append(n.all, m)
	}
	for _, m := range n.all {
		m.machine.up()
	}
	return n
}

const (
	begins = "pre-check peer db02 shared"
	closes = " post-check shared post-check shared post-check shared" // three passes in a row
	goes   = begins + " failover post-failover-check patch failback" + closes
)

// What happens to db01, what still runs then, and how the run ends.
func TestGuideUndo(t *testing.T) {
	type play struct {
		exits map[string][]int
		gone  string
		do    func(t *testing.T, one, two *member)
		ran   string // before it happens, or until then
	}
	abort := func(after time.Duration) func(*testing.T, *member, *member) {
		return func(t *testing.T, one, _ *member) {
			time.Sleep(after)
			one.aborts(t)
		}
	}
	plays := map[string]play{
		"db02 has the lease":                {ran: "pre-check", do: func(*testing.T, *member, *member) {}},
		"failover exits 12":                 {exits: map[string][]int{"failover": {12}}, ran: begins + " failover=12"},
		"post-failover-check exits 12":      {exits: map[string][]int{"post-failover-check": {12}}, ran: begins + " failover post-failover-check=12"},
		"patch exits 11":                    {exits: map[string][]int{"patch": {11}}, ran: begins + " failover post-failover-check patch=11"},
		"Somebody aborts during failover":   {do: abort(3500 * time.Millisecond), ran: begins},
		"The same, and failover then fails": {exits: map[string][]int{"failover": {1}}, do: abort(3500 * time.Millisecond), ran: begins + " failover=1"},
		"Somebody aborts during patch": {ran: begins + " failover post-failover-check patch", do: func(t *testing.T, one, _ *member) {
			time.Sleep(5500 * time.Millisecond)
			id, _ := one.Current()
			if err := one.Abort(t.Context(), id, "kabs"); err == nil || !strings.Contains(err.Error(), "past its point of no return") {
				t.Errorf("the abort: %v", err)
			}
		}},
		"pre-check fails":                      {exits: map[string][]int{"pre-check": {1}}, ran: "pre-check=1"},
		"post-failover-check fails":            {exits: map[string][]int{"post-failover-check": slices.Repeat([]int{1}, 99)}, ran: begins + " failover" + strings.Repeat(" post-failover-check=1", 30)},
		"failover fails":                       {exits: map[string][]int{"failover": {1}}, ran: begins + " failover=1"},
		"The script of patch can't be started": {gone: "patch", ran: begins + " failover post-failover-check"},
		"patch fails":                          {exits: map[string][]int{"patch": {1}}, ran: begins + " failover post-failover-check patch=1"},
	}
	rest := map[string]string{
		"nothing": "",
		"failback, post-check and the shared checks":                      " failback" + closes,
		"failover to its end, failback, post-check and the shared checks": " failover failback" + closes,
		"everything: the abort is refused":                                " failback" + closes,
	}
	rows := table(t, "early")[1:]
	if len(rows) != len(plays) {
		t.Errorf("%d rows, and %d are played", len(rows), len(plays))
	}
	for _, row := range rows {
		t.Run(row[0], func(t *testing.T) {
			p, known := plays[row[0]]
			still, said := rest[row[1]]
			if !known || !said {
				t.Fatalf("nobody plays the row %q", row)
			}
			synctest.Test(t, func(t *testing.T) {
				n := databases(t, nil)
				defer n.down()
				one, two := n.all[0], n.all[1]
				if one.cmds.gone = p.gone; p.exits != nil {
					one.cmds.exits = p.exits
				}
				if row[0] == "db02 has the lease" {
					two.start("patch")
					time.Sleep(4 * time.Second)
				}
				id := one.start("patch")
				if p.do != nil {
					p.do(t, one, two)
				}
				one.Wait()
				if r := one.read(id); !strings.EqualFold(string(r.Result), row[2]) || one.cmds.steps() != p.ran+still {
					t.Errorf("%s, and it ran\n%s\nnot\n%s", r.Result, one.cmds.steps(), p.ran+still)
				}
				two.Wait()
			})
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
	places := map[string][]place{
		"Up to the first command of the point of no return":         {{step: "pre-check"}, {step: "failover"}, {step: "post-failover-check"}, {step: "patch"}, {step: "patch", change: twoCommands}},
		"Each one after that":                                       {{step: "patch", before: []int{0}, change: twoCommands}, {step: "failback"}},
		"In the closing check":                                      {{step: "post-check"}, {step: "post-check", more: map[string][]int{"post-failover-check": {12}}}},
		"In a step that puts something back, when a run ends early": {{step: "failback", more: map[string][]int{"post-failover-check": {12}}}},
		"A group's peer check or shared check":                      {{step: "peer db02"}, {step: "shared"}},
	}
	rows := table(t, "exit-codes")
	if len(rows)-1 != len(places) {
		t.Errorf("%d rows, and %d are played", len(rows)-1, len(places))
	}
	codes := map[string][]int{"0": {0}, "10": {10}, "11": {11}, "12": {12}, "Any other": {1, 13, timedOut, killed}}
	play := func(t *testing.T, p place, code int) (r Run, ran []string, rebooted bool) {
		synctest.Test(t, func(t *testing.T) {
			n := databases(t, p.change)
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
			r, ran = one.read(id), strings.Split(strings.ReplaceAll(one.cmds.steps(), "peer db02", "peer-db02"), " ")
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
						t.Errorf("%s, in %s, exit %d: %q isn't so. %s, by %q, after\n%s", row[0], p.step, code, row[i+1], r.Result, r.RebootBy, strings.Join(ran, " "))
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

// When the tries of a closing check begin, and how its passes are counted.
func TestGuideTries(t *testing.T) {
	rows := table(t, "retry")
	for col := 1; col < len(rows[0]); col++ {
		t.Run(rows[0][col], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n := databases(t, nil)
				defer n.down()
				one := n.all[0]
				one.cmds.takes = 100 * time.Millisecond
				var want []string
				for _, row := range rows[1:] {
					result, count, _ := strings.Cut(row[col], ", ")
					one.cmds.exits["post-check"] = append(one.cmds.exits["post-check"], map[string]int{"fails": 1}[result])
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
					if c.name != "post-check" {
						continue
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
