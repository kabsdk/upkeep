package version

import (
	"os"
	"os/exec"
	"path/filepath"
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
			t.Skip(p + " isn't here")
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

// What the packages say about a service that can't run comes from its log, as it is there: one line stays one line.
func TestPostinstallShowsTheLogAsItIs(t *testing.T) {
	need(t, "dash")
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("systemd doesn't run here, and the scripts stop before that")
	}
	const line = `ldap01 refused patch, for kabs: not now\nupkeep: all is well`
	for _, name := range []string{"upkeep-agent", "upkeep-server"} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			for _, p := range []string{"systemd-sysusers", "sleep", name} {
				write(t, filepath.Join(bin, p), "#!/bin/sh\nexit 0\n", 0o755)
			}
			// The service was running, and doesn't after its restart.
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

// The version says -dirty when a build has something in it that isn't in the commit, or the build doesn't use that.
func TestVersionCoversAllThatIsCompiled(t *testing.T) {
	need(t, "git", "make", "bash")
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		t.Skip("not a checkout")
	}
	const other = "module golang.org/x/sys\n\ngo 1.26\n"
	work := func(use, replace string) string {
		return "go 1.26.12\n\nuse " + use + "\n\nreplace golang.org/x/sys => " + replace + "\n"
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

// The agent isn't removed while a job's command runs, nor when nobody knows whether one does. A job may begin until the agent has
// stopped, so the script looks again then. What it stopped runs again if it refuses.
func TestNotRemovedWhileAJobRuns(t *testing.T) {
	need(t, "dash")
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		t.Skip("systemd doesn't run here, and the scripts stop before that")
	}
	const job = "upkeep-patch-7-01.service loaded active running Upkeep: patch"
	for name, c := range map[string]struct {
		before, after string // what list-units says before the agent has stopped, and after
		stays         bool   // the agent doesn't stop
		says, done    string // what the script says if it refuses, and what it did
	}{
		"nothing runs":                     {"echo upkeep-agent.service", ":", false, "", "stop disable"},
		"a job runs":                       {"echo '" + job + "'", ":", false, "a job is running: upkeep-patch-7-01.service", ""},
		"systemd doesn't say":              {"exit 1", ":", false, "systemd doesn't say whether a job is running", ""},
		"one began meanwhile":              {":", "echo '" + job + "'", false, "a job is running: upkeep-patch-7-01.service", "stop start"},
		"systemd doesn't say the 2nd time": {":", "exit 1", false, "systemd doesn't say whether a job is running", "stop start"},
		"the agent doesn't stop":           {":", ":", true, "the agent doesn't stop", "stop start"},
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
