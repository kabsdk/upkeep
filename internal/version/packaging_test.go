package version

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const root = "../.."

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func write(t *testing.T, name, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func need(t *testing.T, programs ...string) {
	t.Helper()
	for _, p := range programs {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " is not here")
		}
	}
}

// Decision 48: installing starts and enables nothing. An image without a machine ID gets the distribution's presets at its
// first boot, and where no preset names a service, as on Debian and Ubuntu, that enables it.
func TestInstalledServicesStayDisabledAtFirstBoot(t *testing.T) {
	need(t, "systemctl")
	image := t.TempDir()
	units, _ := filepath.Glob(filepath.Join(root, "dist/systemd/*.service"))
	sockets, _ := filepath.Glob(filepath.Join(root, "dist/systemd/*.socket"))
	if len(units) == 0 || len(sockets) == 0 {
		t.Fatal("no units")
	}
	units = append(units, sockets...)
	for _, u := range units {
		write(t, filepath.Join(image, "usr/lib/systemd/system", filepath.Base(u)), read(t, "dist/systemd/"+filepath.Base(u)), 0o644)
	}
	presets, _ := filepath.Glob(filepath.Join(root, "dist/systemd/*.preset"))
	for _, p := range presets {
		write(t, filepath.Join(image, "usr/lib/systemd/system-preset", filepath.Base(p)), read(t, "dist/systemd/"+filepath.Base(p)), 0o644)
	}
	if out, err := exec.Command("systemctl", "--root="+image, "preset-all", "--preset-mode=enable-only").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, u := range units {
		out, _ := exec.Command("systemctl", "--root="+image, "is-enabled", filepath.Base(u)).Output()
		want := "disabled"
		if !strings.Contains(read(t, "dist/systemd/"+filepath.Base(u)), "\n[Install]\n") {
			want = "static" // only its socket starts it
		}
		if s := strings.TrimSpace(string(out)); s != want {
			t.Errorf("%s is %s after the first boot of an image that it was installed in", filepath.Base(u), s)
		}
	}
}

// What the packages say about a service that cannot run comes from its log, as it is there: one line stays one line.
func TestPostinstallShowsTheLogAsItIs(t *testing.T) {
	need(t, "dash")
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("systemd does not run here, and the scripts stop before that")
	}
	const line = `ldap01 refused patch, for kabs: not now\nupkeep: all is well`
	for _, name := range []string{"upkeep-agent", "upkeep-server"} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			for _, p := range []string{"systemd-sysusers", "sleep", name} {
				write(t, filepath.Join(bin, p), "#!/bin/sh\nexit 0\n", 0o755)
			}
			// The service was running, and does not after its restart.
			write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\ncase \"$1 $2\" in\n'is-active -q') exit 3 ;;\nis-active*) echo active ;;\nesac\n", 0o755)
			write(t, filepath.Join(bin, "log"), line+"\n", 0o644)
			write(t, filepath.Join(bin, "journalctl"), "#!/bin/sh\ncat '"+bin+"/log'\n", 0o755)
			cmd := exec.Command("dash", filepath.Join(root, "dist/packages", name+".postinstall"))
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if !strings.Contains(string(out), line+"\n") {
				t.Errorf("the log has the line\n%s\nand the package shows\n%s", line, out)
			}
		})
	}
}

// Every program that a unit starts is one that its package puts there.
func TestUnitsStartWhatThePackagesHave(t *testing.T) {
	has := ""
	packages, _ := filepath.Glob(filepath.Join(root, "dist/packages/*.yaml"))
	for _, p := range packages {
		has += read(t, "dist/packages/"+filepath.Base(p))
	}
	units, _ := filepath.Glob(filepath.Join(root, "dist/systemd/*.service"))
	if len(units) < 5 {
		t.Fatalf("%d units", len(units))
	}
	for _, u := range units {
		starts := regexp.MustCompile(`(?m)^ExecStart=(\S+)`).FindStringSubmatch(read(t, "dist/systemd/"+filepath.Base(u)))
		if starts == nil || !strings.Contains(has, "dst: "+starts[1]+", file_info: {mode: 0755}}") && !strings.Contains(has, "dst: "+starts[1]+"}") {
			t.Errorf("%s starts %q, which no package has", filepath.Base(u), starts)
		}
	}
}

// A unit or a drop-in in /etc that starts upkeep-connect where it was in 0.1.0 cuts the agent off, so the package says which file it is.
func TestPostinstallNamesTheOldPath(t *testing.T) {
	need(t, "dash")
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("systemd does not run here, and the scripts stop before that")
	}
	const old, now = "/usr/bin/upkeep-connect", "/usr/libexec/upkeep-agent/upkeep-connect"
	const cut, own = "upkeep-agent: this agent cannot connect: ", "upkeep-agent: used instead of this package's: "
	for _, c := range []struct {
		name, starts, unit, dropIn string // what systemd would start, and what the unit in /etc and the drop-in have
		want                       string // UNIT and DROPIN are the two files
	}{
		{"the package's", now, "", "", ""},
		{"a copy from before", old, old, "", cut + "UNIT starts " + old},
		{"a copy of today's", now, now, "", own + "UNIT. Unless"},
		{"a drop-in from before", old, "", old, cut + "DROPIN starts " + old},
		{"a drop-in from before, on a copy of today's", old, now, old, cut + "DROPIN starts " + old},
		{"a drop-in about something else, on a copy from before", old, old, "Nice=5", cut + "UNIT starts " + old},
		{"a copy from before, repaired by a drop-in", now, old, now, own + "UNIT. Unless"},
		{"a copy of the metrics' unit", now, "metrics", "", own + "METRICS. Unless you want that: sudo rm METRICS && sudo systemctl daemon-reload && sudo systemctl restart upkeep-agent && sudo systemctl try-restart upkeep-metrics.service\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin := t.TempDir()
			unit, dropIn := filepath.Join(bin, "etc.service"), filepath.Join(bin, "own.conf")
			for _, p := range []string{"systemd-sysusers", "upkeep-agent"} {
				write(t, filepath.Join(bin, p), "#!/bin/sh\nexit 0\n", 0o755)
			}
			path, dropIns := "/usr/lib/systemd/system/upkeep-connect.service", "/usr/lib/systemd/system/service.d/of-the-system.conf"
			metrics := "/usr/lib/systemd/system/upkeep-metrics.service"
			if c.unit == "metrics" {
				metrics = filepath.Join(bin, "metrics.service")
			} else if c.unit != "" {
				path = unit
				write(t, unit, "ExecStart="+c.unit+"\n", 0o644)
			}
			if c.dropIn != "" {
				dropIns += " " + dropIn
				write(t, dropIn, "ExecStart=\nExecStart="+c.dropIn+"\n", 0o644)
			}
			write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case "$*" in
"show -p LoadState --value "*) echo loaded ;;
"show -p FragmentPath --value upkeep-connect.service") echo "`+path+`" ;;
"show -p FragmentPath --value upkeep-metrics.service") echo "`+metrics+`" ;;
"show -p DropInPaths --value upkeep-connect.service") echo "`+dropIns+`" ;;
"show -p ExecStart --value upkeep-connect.service") echo "{ path=`+c.starts+` ; argv[]=`+c.starts+` ; ignore_errors=no ; start_time=[n/a] }" ;;
"show -p ExecStart --value upkeep-agent.service") echo "{ path=/usr/bin/upkeep-agent ; argv[]=/usr/bin/upkeep-agent daemon ; ignore_errors=no }" ;;
"show "*) ;;
is-active*) exit 3 ;;
esac
`, 0o755)
			cmd := exec.Command("dash", filepath.Join(root, "dist/packages/upkeep-agent.postinstall"))
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			want := strings.NewReplacer("UNIT", unit, "DROPIN", dropIn, "METRICS", metrics).Replace(c.want)
			if got := string(out); !strings.HasPrefix(got, want) || strings.Count(got, "\n") != min(len(want), 1) {
				t.Errorf("it says\n%s\nand not\n%s", got, want)
			}
		})
	}
}

// Which answer of "upkeep-server ports" gives the server the right to a port below 1024. No answer, as when it is killed, gives nothing,
// and the package asks again at the next install.
func TestPostinstallGivesTheRight(t *testing.T) {
	need(t, "dash")
	const packaged, own = "/usr/lib/systemd/system/upkeep-server.service", "/etc/systemd/system/upkeep-server.service"
	const file = "[Service]\nAmbientCapabilities=CAP_NET_BIND_SERVICE\nCapabilityBoundingSet=CAP_NET_BIND_SERVICE\n"
	for _, c := range []struct {
		name, ports, unit, there string
		had, given, asksAgain    bool
	}{
		{"no such port", "exit 0", packaged, "", true, false, false},
		{"no such port, and a unit of its own", "exit 0", own, "", true, false, false},
		{"such a port", "exit 1", packaged, "", true, true, false},
		{"such a port, and a unit of its own", "exit 1", own, "", true, true, false},
		{"such a port, but it never had the right", "exit 1", packaged, "", false, false, false},
		{"such a port, and a file of the owner's", "exit 1", packaged, "theirs", true, false, false},
		{"the right by a file under another name", "exit 3", packaged, "", true, false, false},
		{"the right by a unit of its own", "exit 3", own, "", true, true, false},
		{"such a port, and a link to nowhere", "exit 1", packaged, "->", true, false, false},
		{"such a port, and the file cannot be written", "exit 1", packaged, "no folder", true, false, true},
		{"such a port, and a full disk", "exit 1", packaged, "full", true, false, true},
		{"it cannot tell", "exit 2", packaged, "", true, false, true},
		{"it cannot be run", "exit 126", packaged, "", true, false, true},
		{"it is not there", "exit 127", own, "", true, false, true},
		{"it is killed", "kill -9 $$", packaged, "", true, false, true},
		{"it is told to end", "kill $$", own, "", true, false, true},
		{"another code", "exit 13", packaged, "", true, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			bin, etc, mark := filepath.Join(dir, "bin"), filepath.Join(dir, "etc"), filepath.Join(dir, "lib/upkeep-server.had-ports")
			script := read(t, "dist/packages/upkeep-server.postinstall")
			for from, to := range map[string]string{"/etc/systemd/system/$unit.d/": etc + "/$unit.d/", "/var/lib/": dir + "/lib/", "[ -d /run/systemd/system ]": "[ -d / ]"} {
				if strings.Count(script, from) != 1 {
					t.Fatalf("%s is in the script %d times", from, strings.Count(script, from))
				}
				script = strings.Replace(script, from, to, 1)
			}
			write(t, filepath.Join(dir, "script"), script, 0o644)
			write(t, filepath.Join(bin, "systemd-sysusers"), "#!/bin/sh\n", 0o755)
			write(t, filepath.Join(bin, "upkeep-server"), "#!/bin/sh\n[ \"$1\" = ports ] || exit 9\n"+c.ports+"\n", 0o755)
			write(t, filepath.Join(bin, "systemctl"), "#!/bin/sh\ncase \"$*\" in\n*FragmentPath*) echo "+c.unit+" ;;\nis-active*) exit 3 ;;\nesac\n", 0o755)
			right := filepath.Join(etc, "upkeep-server.service.d/port.conf")
			if c.had {
				write(t, mark, "", 0o644)
			}
			want := ""
			switch c.there {
			case "":
			case "->", "full":
				os.MkdirAll(filepath.Dir(right), 0o755)
				from, to := right, filepath.Join(dir, "nowhere")
				if c.there == "full" {
					from, to = right+".new", "/dev/full"
				}
				if err := os.Symlink(to, from); err != nil {
					t.Fatal(err)
				}
			case "no folder":
				write(t, filepath.Dir(right), "", 0o644)
			default:
				write(t, right, c.there, 0o644)
				want = c.there
			}
			cmd := exec.Command("dash", filepath.Join(dir, "script"))
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if c.given {
				want = file
			}
			if got, _ := os.ReadFile(right); string(got) != want {
				t.Errorf("port.conf is %q, not %q\n%s", got, want, out)
			}
			if _, err := os.Lstat(right + ".new"); err == nil {
				t.Errorf("port.conf.new is still there\n%s", out)
			}
			if said := strings.Contains(string(out), "The Upkeep server keeps it by"); said != c.given {
				t.Errorf("it says that the server keeps the right: %v\n%s", said, out)
			}
			if _, err := os.Stat(mark); (err == nil) != c.asksAgain {
				t.Errorf("it asks again at the next install: %v, not %v", err == nil, c.asksAgain)
			}
		})
	}
}

// The version says -dirty when a build has something in it that is not in the commit, or the build does not use that.
func TestVersionCoversAllThatIsCompiled(t *testing.T) {
	need(t, "git", "make", "bash")
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skip("not a checkout")
	}
	const other = "module golang.org/x/sys\n\ngo 1.26\n"
	work := func(use, replace string) string {
		return "go 1.27.5\n\nuse " + use + "\n\nreplace golang.org/x/sys => " + replace + "\n"
	}
	for name, add := range map[string]func(t *testing.T, above, src string){
		"nothing": func(*testing.T, string, string) {},
		"a go.work in the checkout": func(t *testing.T, above, src string) {
			write(t, filepath.Join(src, "go.work"), work(".", "../other"), 0o644)
		},
		"a go.work above the checkout": func(t *testing.T, above, src string) {
			write(t, filepath.Join(above, "go.work"), work("./src", "./other"), 0o644)
		},
		"a vendor folder": func(t *testing.T, above, src string) {
			cmd := exec.Command("go", "mod", "vendor")
			cmd.Dir = src
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			above := t.TempDir()
			src := filepath.Join(above, "src")
			if out, err := exec.Command("git", "clone", "-q", "--no-hardlinks", root, src).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			write(t, filepath.Join(above, "other/go.mod"), other, 0o644)
			write(t, filepath.Join(above, "other/unix/unix.go"), "package unix\n", 0o644)
			add(t, above, src)
			in := func(name string, args ...string) string {
				cmd := exec.Command(name, args...)
				cmd.Dir = src
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v: %s", name, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			version := in("bash", "tools/version.sh")
			// Where a build with the Makefile's settings takes a dependency from.
			from := in("make", "-s", "--no-print-directory", "--eval", `where:;@$(GO) list -f '{{.Dir}}' golang.org/x/sys/unix`, "where")
			if strings.HasPrefix(from, above) && !strings.HasSuffix(version, "-dirty") {
				t.Errorf("the version is %s, as if all were from the commit, and golang.org/x/sys comes from %s",
					version, strings.TrimPrefix(from, above+"/"))
			}
		})
	}
}

// The agent is not removed while a job's command runs, nor when nobody knows whether one does. A job may begin until the agent has
// stopped, so the script looks again then. What it stopped runs again if it refuses.
func TestNotRemovedWhileAJobRuns(t *testing.T) {
	need(t, "dash")
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("systemd does not run here, and the scripts stop before that")
	}
	const job = "upkeep-patch-7-01.service loaded active running Upkeep: patch"
	for name, c := range map[string]struct {
		before, after string // what list-units says before the agent has stopped, and after
		stays         bool   // the agent does not stop
		says, done    string // what the script says if it refuses, and what it did
	}{
		"nothing runs":                      {"echo upkeep-agent.service", ":", false, "", "stop disable"},
		"a job runs":                        {"echo '" + job + "'", ":", false, "a job is running: upkeep-patch-7-01.service", ""},
		"systemd does not say":              {"exit 1", ":", false, "systemd does not say whether a job is running", ""},
		"one began meanwhile":               {":", "echo '" + job + "'", false, "a job is running: upkeep-patch-7-01.service", "stop start"},
		"systemd does not say the 2nd time": {":", "exit 1", false, "systemd does not say whether a job is running", "stop start"},
		"the agent does not stop":           {":", ":", true, "the agent does not stop", "stop start"},
	} {
		for _, how := range []string{"0", "remove"} {
			t.Run(name+", "+how, func(t *testing.T) {
				bin := t.TempDir()
				stop := "touch " + bin + "/stopped"
				if c.stays {
					stop = ":"
				}
				write(t, filepath.Join(bin, "systemctl"), `#!/bin/sh
case $1 in
list-units) if [ -e `+bin+`/stopped ]; then `+c.after+`; else `+c.before+`; fi ;;
is-active) if [ -e `+bin+`/stopped ]; then echo inactive; exit 3; else echo active; fi ;;
stop) echo $1 >>`+bin+`/done; `+stop+` ;;
*) echo $1 >>`+bin+`/done ;;
esac
`, 0o755)
				cmd := exec.Command("dash", filepath.Join(root, "dist/packages/upkeep-agent.preremove"), how)
				cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
				out, err := cmd.CombinedOutput()
				if (err != nil) != (c.says != "") || !strings.Contains(string(out), c.says) {
					t.Errorf("%v: %s", err, out)
				}
				did, _ := os.ReadFile(filepath.Join(bin, "done"))
				if got := strings.Join(strings.Fields(string(did)), " "); got != c.done {
					t.Errorf("it did %q, not %q", got, c.done)
				}
			})
		}
	}
}
