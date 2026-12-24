package jobs

import (
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/guidetest"
	"github.com/kabsdk/upkeep/internal/lease"
	"github.com/kabsdk/upkeep/internal/link"
	"github.com/kabsdk/upkeep/internal/runner"
)

// The guide's chapter "Writing jobs" has its jobs and its tables from here: these tests read them out of the page, and play each row.

// table is the first table of a section, with its first row, as a reader sees it.
func table(t *testing.T, id string) (rows [][]string) {
	t.Helper()
	s, _, _ := strings.Cut(guidetest.Section(t, id), "</table>")
	for _, r := range regexp.MustCompile(`(?s)<tr>(.*?)</tr>`).FindAllStringSubmatch(s, -1) {
		var row []string
		for _, c := range regexp.MustCompile(`(?s)<t[hd]>(.*?)</t[hd]>`).FindAllStringSubmatch(r[1], -1) {
			row = append(row, strings.Join(strings.Fields(guidetest.Shown(strings.ReplaceAll(c[1], "<br>", " "))), " "))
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
	for _, m := range regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindAllStringSubmatch(guidetest.Section(t, id), -1) {
		s := strings.TrimPrefix(guidetest.Shown(m[1]), "jobs:\n")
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

// ldaps are the two members of the guide's group, with the config that it shows.
func ldaps(t *testing.T) []*agentconfig.Config {
	t.Helper()
	conf, configs := guidetest.Shown(regexp.MustCompile(`(?s)<pre><code>(.*?)</code></pre>`).FindStringSubmatch(guidetest.Section(t, "group-config"))[1]), []*agentconfig.Config(nil)
	for _, name := range []string{"ldap01.infra.example.com", "ldap02.infra.example.com"} {
		text := conf
		for _, own := range []string{"agent_name: ", "ldaps://"} { // the two places that the text names
			if strings.Count(text, own+"ldap01.infra.example.com") != 1 {
				t.Fatalf("%sldap01 isn't there once", own)
			}
			text = strings.Replace(text, own+"ldap01.infra.example.com", own+name, 1)
		}
		c, err := agentconfig.Parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		configs = append(configs, c)
	}
	return configs
}

func TestGuideGroup(t *testing.T) {
	configs := ldaps(t)
	for _, c := range configs {
		r := agentconfig.Check(c, agentconfig.Files{FS: inOrder{c}, Top: "/"})
		for _, p := range slices.Concat(r.Problems, r.Warnings) {
			if strings.HasPrefix(p.Field, "jobs") || strings.HasPrefix(p.Field, "group") {
				t.Errorf("%s: %s: %s", c.AgentName, p.Field, p.Msg)
			}
		}
	}
	if configs[0].Group.Hash() != configs[1].Group.Hash() {
		t.Error("the members' blocks differ")
	}
}

// night writes down what ldap01 and ldap02 do, in the words of the guide's pictures.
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
	for _, c := range ldaps(t) {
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

// said is what a member did, from one of the lines on and without those that aren't about it. What is one box in a picture is one line, and a line begins with * while it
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
		{`((?:\* )?)ME: pre-check\nME: pre-check\n`, "${1}ME: pre-check passes\n"},
		{`(?:\* ME: post-check\n\* ME: post-check\n\* ME: shared\n){3}`, "* ME: closing check and shared check pass, three times in a row\n"},
		{`(?:\* ME: post-check fails\n)+`, "* ME: closing check fails, until its retry runs out\n"},
		{`ME: shared\n`, "ME: shared check passes\n"},
	} {
		s = regexp.MustCompile(strings.ReplaceAll(r[0], "ME", me)).ReplaceAllString(s, strings.ReplaceAll(r[1], "ME", me))
	}
	return s
}

// inTurn says whether a text has these parts, one after the other.
func inTurn(t *testing.T, id string, parts ...string) {
	t.Helper()
	_, s, _ := strings.Cut(guidetest.Section(t, id), "<desc>")
	s, _, _ = strings.Cut(s, "</desc>")
	for _, p := range parts {
		_, rest, ok := strings.Cut(s, p)
		if !ok {
			t.Errorf("the description of the picture in %s doesn't say %q, or not in its place: %q is left", id, p, s)
			return
		}
		s = rest
	}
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
		if got := strings.NewReplacer("ldap01", "ldap02", "ldap02", "ldap01").Replace(second); got != first {
			t.Errorf("ldap02 does\n%s\nand ldap01\n%s", second, first)
		}
		first = strings.Replace(strings.Replace(first, "peer check\n", "peer check: does it serve?\n", 1), "peer check\n", "peer check again\n", 1)
		got := first + "Upkeep server > ldap02: start patch\nldap02: the same, with ldap01 as the other member"
		if want := strings.Join(guidetest.Picture(t, "normal-night"), "\n"); got != want {
			t.Errorf("it goes\n%s\n\nand the picture says\n%s", got, want)
		}
	})
	inTurn(t, "normal-night", "starts patch on ldap01", "pre-check passes", "asks ldap02 for the lease", "ldap02 says yes", "ldap01 has the lease", "directly that ldap02 serves",
		"the shared address answers", "patches", "checks ldap02 again", "reboots", "still has the lease", "ldap02 says yes", "closing check and the shared check pass three times in a row",
		"the lease is over", "patch has succeeded", "starts patch on ldap02")
}

// What ldap01 does on the other night goes as the picture says. TestGuideFailedNight in internal/server has the schedule.
func TestGuideFailedNight(t *testing.T) {
	var want []string
	for _, l := range guidetest.Picture(t, "failed-night") {
		if strings.Contains(l, "ldap01") || strings.HasSuffix(l, "has the lease") {
			want = append(want, l)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		n := newNight(t)
		defer n.down()
		one, two := n.all[0], n.all[1]
		one.cmds.exits["post-check"] = slices.Repeat([]int{1}, 99)
		n.patches(one, true, Blocked)
		id := two.start("patch")
		two.Wait()
		if r := two.read(id); r.Result != Deferred {
			t.Errorf("ldap02: %s", r.Result)
		}
		time.Sleep(24 * time.Hour)
		one.has("for patch #1")
		one.cmds.set(func(f *fakeCommands) { f.exits["post-check"] = nil })
		n.add("ldap01: you repair ldap01, and run sudo upkeep unblock")
		one.unblocks(t)
		n.patches(one, false, Succeeded)

		got := n.said(one, 0, "^ldap02|: no$")
		// What the first picture has is left out here.
		got = regexp.MustCompile(`(?s)^.*?(\* has the lease\n).*?\* ldap01: patch\n.*?\* ldap01: reboot\n.*?(\* ldap01: closing)`).ReplaceAllString(got, "$1* ldap01: patch, reboot\n$2")
		got = regexp.MustCompile(`(?s)(ldap01: start patch\n).*?(\* has the lease\n).*(ldap01 > Upkeep)`).ReplaceAllString(got, "$1$2* ldap01: patch, as on a normal night\n$3")
		if want := strings.Join(want, "\n") + "\n"; got != want {
			t.Errorf("it goes\n%s\n\nand the picture says\n%s", got, want)
		}
	})
	inTurn(t, "failed-night", "has the lease", "patched and rebooted", "closing check fails until its retry runs out", "patch failed", "is blocked", "keeps the lease", "schedule is blocked and skips ldap02",
		"stays up", "sudo upkeep unblock", "pass three times in a row", "the lease is over", "still blocked", "starts it by hand", "starts patch on ldap01", "has the lease", "succeeds", "no longer blocked",
		"starts patch on ldap02")
}

// Each row of the table on the lease after a reboot.
func TestGuideAfterABoot(t *testing.T) {
	silent := func(n *network) { n.set(func(n *network) { n.cut = n.all[1].name }) }
	plays := map[string]struct {
		size int
		away time.Duration
		do   func(n *network)
	}{
		"Every member says yes":        {2, time.Minute, func(*network) {}},
		"Another member has the lease": {2, time.Minute, nil},
		"was back within boot_timeout": {2, time.Minute, silent},
		"was away for longer":          {2, 16 * time.Minute, silent},
		"knows of a third one's lease": {3, time.Minute, func(n *network) {
			two := n.all[1]
			two.down()
			s := two.Member().View().State
			s.Notes = map[string]lease.Lease{n.all[2].name: {ID: "old", Run: runner.RunID{Job: "patch", Number: 1}, By: "root", Since: time.Now()}}
			if err := durable.WriteJSON(two.dir+"/lease.json", s); err != nil {
				t.Fatal(err)
			}
			two.up()
			n.set(func(n *network) { n.cut = n.all[2].name })
		}},
	}
	says := []struct{ words, is string }{
		{"The run goes on at once", "goes on after 0s"},
		{"The agent is blocked", "blocked after 0s"},
		{"The run goes on, with a warning", "goes on after 1m0s, with a warning"},
		{"The run waits for them, for as long as boot_timeout. Then the agent is blocked", "blocked after 15m0s"},
		{"The run waits for that one, for as long as boot_timeout. If that lease isn't over by then, the agent is blocked", "blocked after 16m0s"},
	}
	rows := table(t, "after-a-boot")[1:]
	if len(rows) != len(plays) {
		t.Errorf("%d rows, and %d are played", len(rows), len(plays))
	}
	for _, row := range rows {
		t.Run(row[0], func(t *testing.T) {
			var when, want string
			for k := range plays {
				if strings.Contains(row[0], k) {
					when = k
				}
			}
			for _, s := range says {
				if strings.HasPrefix(row[1], s.words) {
					want = s.is
				}
			}
			if when == "" || want == "" {
				t.Fatalf("nobody plays it, or knows what it says: %q", row[1])
			}
			p := plays[when]
			synctest.Test(t, func(t *testing.T) {
				n := newGroup(t, p.size)
				defer n.down()
				one := n.all[0]
				id := one.rebooting("reboot")
				if p.do != nil {
					p.do(n)
					one.boots(p.away)
				} else { // it is restored from a backup, and another one has the lease by now
					restore := one.keep()
					one.boots(p.away)
					one.Wait()
					n.all[1].cmds.takes = time.Hour
					n.all[1].start("k3s")
					time.Sleep(time.Hour + time.Minute)
					one.down()
					restore()
					one.boot = "a third"
					one.up()
					defer n.all[1].Wait()
				}
				up := time.Now()
				var next time.Time
				one.cmds.set(func(f *fakeCommands) {
					f.starts = func(*fakeCommand) {
						if next.IsZero() {
							next = time.Now()
						}
					}
				})
				one.Wait()
				r, got := one.read(id), ""
				if r.Result == Blocked {
					got = "blocked after " + r.Ended.Sub(up).Round(time.Second).String()
					if !next.IsZero() {
						t.Error("and it went on")
					}
				} else {
					got = "goes on after " + next.Sub(up).Round(time.Second).String()
					if slices.ContainsFunc(r.Steps, func(s StepRecord) bool { return s.Warning != "" }) {
						got += ", with a warning"
					}
				}
				if got != want {
					t.Errorf("%s: it %s, and the table says that it %s: %s", row[0], got, want, r.reason())
				}
			})
		})
	}
}
