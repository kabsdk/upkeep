package agent

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/scrape"
)

// These tests run the agent as its service, and ask it with upkeep-agent, as root on a machine made for them:
// test/systemd/run.sh runs them in a container, with the program and the service in place. Anywhere else they are
// skipped.

const serviceConfig = `
version: 1
agent_name: app01.example.com
upkeep_server: {name: patch01.example.com}
jobs:
  patch:
    steps:
      - {name: pre-check, run: [/usr/libexec/upkeep-test/do, look]}
      - {name: drain, lease: true, undo: uncordon, run: [/usr/libexec/upkeep-test/do, drain]}
      - {name: patch, lease: true, run: [/usr/libexec/upkeep-test/do, patch]}
      - {name: uncordon, lease: true, run: [/usr/libexec/upkeep-test/do, uncordon], retry: {every: 1s, for: 1m}}
      - {name: post-check, lease: true, run: [/usr/libexec/upkeep-test/do, healthy], retry: {every: 1s, for: 3s}}
`

const (
	play    = "/run/upkeep-test/" // what each program does now, by its argument, and what ran
	service = "upkeep-agent.service"
)

func needs(t *testing.T, part string) {
	t.Helper()
	if os.Getenv("UPKEEP_SYSTEMD_TEST") != part {
		t.Skip("needs UPKEEP_SYSTEMD_TEST=" + part + ": see test/systemd/run.sh")
	}
}

func write(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), mode)); err != nil {
		t.Fatal(err)
	}
}

// sh runs a command, and gives what it said and its exit code.
func sh(t *testing.T, argv ...string) (string, int) {
	t.Helper()
	out, err := osexec.Command(argv[0], argv[1:]...).CombinedOutput()
	if exit := (*osexec.ExitError)(nil); errors.As(err, &exit) {
		return string(out), exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), 0
}

// must runs a command that has to work.
func must(t *testing.T, argv ...string) string {
	t.Helper()
	out, code := sh(t, argv...)
	if code != 0 {
		t.Fatalf("%s: exit code %d\n%s", strings.Join(argv, " "), code, out)
	}
	return out
}

// says runs upkeep-agent, and checks its exit code and that its answer has all of this.
func says(t *testing.T, args string, code int, want ...string) {
	t.Helper()
	out, got := sh(t, append([]string{"/usr/bin/upkeep-agent"}, strings.Fields(args)...)...)
	if got != code {
		t.Errorf("upkeep-agent %s: exit code %d, want %d\n%s", args, got, code, out)
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("upkeep-agent %s does not say %q:\n%s", args, w, out)
		}
	}
}

// jobLog gives the messages in the job log that match, once the journal has written down all that it got.
func jobLog(t *testing.T, match ...string) string {
	t.Helper()
	must(t, "journalctl", "--sync")
	return must(t, append([]string{"journalctl", "-t", "upkeep-agent", "_UID=0", "-o", "cat"}, match...)...)
}

// watching is an upkeep-agent that still runs.
type watching struct {
	t   *testing.T
	cmd *osexec.Cmd
	mu  sync.Mutex
	out bytes.Buffer
}

func (w *watching) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(b)
}

func (w *watching) said() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.String()
}

func watch(t *testing.T, args ...string) *watching {
	t.Helper()
	w := &watching{t: t, cmd: osexec.Command("/usr/bin/upkeep-agent", args...)}
	w.cmd.Stdout, w.cmd.Stderr = w, w
	if err := w.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *watching) ends(code int, want string) {
	w.t.Helper()
	_ = w.cmd.Wait()
	if got := w.cmd.ProcessState.ExitCode(); got != code || !strings.Contains(w.said(), want) {
		w.t.Errorf("exit code %d, want %d and %q:\n%s", got, code, want, w.said())
	}
}

// until waits until something is so.
func until(t *testing.T, what string, so func() bool) {
	t.Helper()
	for start := time.Now(); !so(); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			t.Fatalf("after a minute, still not: %s\n%s", what, jobLog(t, "-n", "50"))
		}
	}
}

func ran() string {
	b, _ := os.ReadFile(play + "ran")
	return strings.Join(strings.Fields(string(b)), " ")
}

// holds makes a program wait, once it is started, until it may go on.
func holds(t *testing.T, name string) (started func(), goOn func()) {
	t.Helper()
	os.Remove(play + "go")
	write(t, play+name, "touch "+play+"held; while [ ! -e "+play+"go ]; do sleep 0.1; done", 0o600)
	os.Remove(play + "held")
	started = func() {
		t.Helper()
		until(t, name+" runs", func() bool { _, err := os.Stat(play + "held"); return err == nil })
	}
	goOn = func() {
		os.Remove(play + name)
		write(t, play+"go", "", 0o600)
	}
	return started, goOn
}

func setUp(t *testing.T) {
	t.Helper()
	// No command of the test before this one may be left, or its files.
	must(t, "systemctl", "stop", service)
	must(t, "systemctl", "stop", "upkeep-patch-*")
	for _, dir := range []string{play, agentconfig.StateDir} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "/usr/libexec/upkeep-test/do",
		"#!/bin/sh\necho \"doing $1\"\necho \"$1\" >>"+play+"ran\nif [ -e "+play+"$1 ]; then . "+play+"$1; fi\n", 0o755)
	write(t, play+"ran", "", 0o600)
	write(t, agentconfig.DefaultPath, serviceConfig, 0o640)
	write(t, "/etc/systemd/system/upkeep-agent.service.d/test.conf", "[Service]\nRestartSec=1s\n", 0o644)
	must(t, "systemctl", "daemon-reload")
	must(t, "systemctl", "restart", service)
}

func TestSystemdService(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	all := "look drain patch uncordon healthy"

	says(t, "run patch", 0, " patch #1 started, asked for by ", "step patch: command 03, /usr/libexec/upkeep-test/do patch\n  doing patch\n",
		"step patch passed in ", "\npatch #1 succeeded after ")
	if ran() != all {
		t.Errorf("ran %q", ran())
	}
	log := jobLog(t, "UPKEEP_RUN=patch-1", "UPKEEP_JOB=patch", "UPKEEP_RESULT=succeeded")
	if !strings.HasPrefix(log, "patch-1: succeeded after ") || strings.Count(log, "\n") != 1 {
		t.Errorf("the job log says %q", log)
	}
	// A job may stop the journal for a while. The agent goes on without it, and one that starts meanwhile does too.
	journal := []string{"systemd-journald.service", "systemd-journald.socket", "systemd-journald-dev-log.socket"}
	pid := func() string { return must(t, "systemctl", "show", "-p", "MainPID", "--value", service) }
	for _, restart := range []bool{false, true} {
		must(t, append([]string{"systemctl", "stop"}, journal...)...)
		if restart {
			must(t, "systemctl", "restart", service)
		}
		was := pid()
		says(t, "run unheard", 1, "refused: the config has no job")
		must(t, append([]string{"systemctl", "start"}, journal...)...)
		says(t, "run pacth", 1, `upkeep-agent: refused: the config has no job "pacth"; its jobs are patch`)
		if pid() != was {
			t.Errorf("it ended while the journal was stopped; started meanwhile: %v", restart)
		}
	}
	if log := jobLog(t, "UPKEEP_JOB=pacth"); strings.Count(log, "not started: refused: the config has no job") != 2 {
		t.Errorf("the job log says %q", log)
	}
	says(t, "abort", 1, "upkeep-agent: refused: no job is running")
	says(t, "unblock", 1, "upkeep-agent: refused: it is not blocked")

	// The socket is root's alone, and the kernel says who asks.
	if out := must(t, "stat", "-c", "%U %a", "/run/upkeep", "/run/upkeep/agent.sock"); out != "root 711\nroot 600\n" {
		t.Errorf("the socket and its directory: %q", out)
	}
	if out, code := sh(t, "setpriv", "--reuid=65534", "--regid=65534", "--clear-groups", "/usr/bin/upkeep-agent", "abort"); code != 2 || !strings.Contains(out, "only root may do this: sudo upkeep-agent abort") {
		t.Errorf("as nobody: %d, %s", code, out)
	}

	// A second agent would start every command twice.
	if out, code := sh(t, "/usr/bin/upkeep-agent", "daemon"); code != 1 || !strings.Contains(out, "another upkeep-agent is running on this machine already") {
		t.Errorf("a second agent: %d, %s", code, out)
	}
	says(t, "abort", 1, "no job is running") // and the first one still answers
}

// The agent goes by the key and the list of machines that it read when it started: it says when they are others now, and logs what is wrong
// with them.
func TestSystemdMachines(t *testing.T) {
	needs(t, "agent")
	const key, list = "/etc/upkeep/agent.key", "/etc/upkeep/machines"
	t.Cleanup(func() { sh(t, "rm", "-f", key, list) })
	setUp(t)
	changed := func() bool {
		out, _ := sh(t, "/usr/bin/upkeep-agent", "status")
		return strings.Contains(out, "Changed:")
	}
	restart := func(files string) {
		t.Helper()
		says(t, "status", 0, "Changed:  "+files+" changed, and the agent does not use that yet. To use it: sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent")
		must(t, "systemctl", "restart", service)
		if changed() {
			t.Error("it asks for a restart after the restart")
		}
	}
	must(t, "/usr/bin/upkeep-agent", "key")
	restart(key)
	server := "server patch01.example.com sha256//" + strings.Repeat("A", 43) + "=\n"
	write(t, list, server, 0o644)
	restart(list)
	write(t, list, server+"agent app01.infra.example.com sha256//cut\n", 0o644)
	if changed() {
		t.Error("it asks for a restart for a line that the agent has no use for")
	}
	must(t, "systemctl", "restart", service)
	if log := jobLog(t); !strings.Contains(log, list+", line 2: the key's hash has 11 characters, and not 52: its end is missing") {
		t.Errorf("the log does not say what is wrong with the list:\n%s", log)
	}
	write(t, list, "# nobody\n", 0o644)
	restart(list)
}

// upkeep-connect reaches the agent on a socket of its own, as its own user and as nobody else (decision 32).
func TestSystemdConnect(t *testing.T) {
	needs(t, "agent")
	sh(t, "userdel", "upkeep-connect") // a user that an earlier run left; it may not be there
	setUp(t)
	t.Cleanup(func() { sh(t, "userdel", "upkeep-connect") })

	// Without its user, there is no socket, and the agent says why.
	if _, code := sh(t, "test", "-e", "/run/upkeep/connect.sock"); code == 0 {
		t.Error("a socket for upkeep-connect, without a user for it")
	}
	says(t, "status", 0, "Server:   not connected since ", ": upkeep-connect is not installed: there was no user upkeep-connect when the agent started. "+
		"Once it is, restart the agent: sudo systemctl restart upkeep-agent")

	// Once there is, the agent asks for a restart.
	must(t, "useradd", "--system", "--no-create-home", "--shell", "/usr/sbin/nologin", "upkeep-connect")
	says(t, "status", 0, "Changed:  the user or group upkeep-connect changed, and the agent does not use that yet. To use it: "+
		"sudo upkeep-agent check-config && sudo systemctl restart upkeep-agent")
	must(t, "systemctl", "restart", service)
	if out, _ := sh(t, "/usr/bin/upkeep-agent", "status"); strings.Contains(out, "Changed:") {
		t.Errorf("after the restart: %s", out)
	}
	if out := must(t, "stat", "-c", "%U %G %a", "/run/upkeep", "/run/upkeep/connect.sock"); out != "root root 711\nroot upkeep-connect 660\n" {
		t.Errorf("the socket for upkeep-connect and its directory: %q", out)
	}
	// The machine has no key, which comes before whether upkeep-connect has connected.
	says(t, "status", 0, "Server:   not connected since ", ": there is no /etc/upkeep/agent.key: sudo upkeep-agent key makes it, and prints this machine's line for the others")

	// Nobody else can open the socket. One in its group is refused by user ID.
	connect := func(group string) string {
		out, _ := sh(t, "setpriv", "--reuid=65534", "--regid="+group, "--clear-groups", "timeout", "3", "/usr/libexec/upkeep-agent/upkeep-connect", "daemon")
		return out
	}
	if out := connect("65534"); !strings.Contains(out, "cannot reach the agent: dial unix /run/upkeep/connect.sock: connect: permission denied") {
		t.Errorf("as nobody: %s", out)
	}
	if out := connect("upkeep-connect"); !strings.Contains(out, "the connection to the agent ended: the agent ended the connection before it sent the settings. "+
		"It takes only user upkeep-connect, and its journal says why") {
		t.Errorf("as nobody in the group upkeep-connect: %s", out)
	}
	must(t, "journalctl", "--sync")
	if log := must(t, "journalctl", "-u", service, "-o", "cat"); !strings.Contains(log, " is user ID 65534, and only user upkeep-connect may connect here") {
		t.Errorf("the agent's journal: %s", log)
	}

	// upkeep-connect itself connects, and gets its settings. This machine has no key, and the agent says so.
	cmd := osexec.Command("setpriv", "--reuid=upkeep-connect", "--regid=upkeep-connect", "--clear-groups", "/usr/libexec/upkeep-agent/upkeep-connect", "daemon")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})
	until(t, "upkeep-connect has connected", func() bool {
		sh(t, "journalctl", "--sync")
		out := must(t, "journalctl", "-u", service, "-o", "cat")
		return strings.Contains(out, fmt.Sprintf("upkeep-connect connected to the agent, as PID %d", cmd.Process.Pid))
	})
	says(t, "status", 0, "Server:   not connected since ", ": there is no /etc/upkeep/agent.key: sudo upkeep-agent key makes it, and prints this machine's line for the others")
}

// The agent's metrics get to Prometheus through a file, and through a process that is not the agent (decision 62).
func TestSystemdMetrics(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	const socket, dir, file = "upkeep-metrics.socket", "/run/upkeep-metrics", "/run/upkeep-metrics/metrics"
	says(t, "status", 0, "Metrics:  off; for Prometheus to get them: sudo systemctl enable --now "+socket)
	must(t, "systemctl", "start", socket)
	t.Cleanup(func() { must(t, "systemctl", "stop", socket) })
	says(t, "status", 0, "Metrics:  on 127.0.0.1:9138, for this machine only")
	get := func() string {
		t.Helper()
		r, err := http.Get("http://127.0.0.1:9138/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, err := io.ReadAll(r.Body)
		if err != nil || r.StatusCode != 200 {
			t.Fatalf("%d, %v", r.StatusCode, err)
		}
		return string(b)
	}
	until(t, "the agent has written its metrics", func() bool { return strings.Contains(get(), "\nupkeep_agent_up 1\n") })
	for _, want := range []string{`upkeep_agent_info{agent="app01.example.com",`, `upkeep_blocked_since_timestamp_seconds{upkeep_job="patch"} 0`} {
		if got := get(); !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
	if out := must(t, "stat", "-c", "%U %G %a", dir, file); out != "root upkeep-metrics 750\nroot upkeep-metrics 640\n" {
		t.Errorf("the file and its directory: %q", out)
	}

	// Another agent writes in the same directory, or upkeep-metrics, which goes on, would never see its file.
	was, pid := must(t, "stat", "-c", "%i", dir), must(t, "systemctl", "show", "-p", "MainPID", "upkeep-metrics.service")
	must(t, "systemctl", "stop", service)
	must(t, "touch", "-d", "2 minutes ago", file)
	if got := get(); !strings.Contains(got, "\nupkeep_agent_up 0\n") || strings.Contains(got, "upkeep_agent_info") {
		t.Errorf("while the agent is stopped:\n%s", got)
	}
	must(t, "systemctl", "start", service)
	until(t, "the new agent has written its metrics", func() bool { return strings.Contains(get(), "\nupkeep_agent_up 1\n") })
	if now := must(t, "stat", "-c", "%i", dir); now != was {
		t.Errorf("the directory was %s, and is %s", was, now)
	}
	if now := must(t, "systemctl", "show", "-p", "MainPID", "upkeep-metrics.service"); now != pid {
		t.Errorf("upkeep-metrics was %s, and is %s", pid, now)
	}

	// Without its group.
	must(t, "groupmod", "-n", "upkeep-gone", scrape.Agent.User)
	t.Cleanup(func() { must(t, "groupmod", "-n", scrape.Agent.User, "upkeep-gone") })
	must(t, "systemctl", "restart", service)
	until(t, "upkeep-agent status says why there are no metrics", func() bool {
		out, _ := sh(t, "/usr/bin/upkeep-agent", "status")
		return strings.Contains(out, "Metrics:  the agent cannot write them: there is no group upkeep-metrics")
	})
	if out := must(t, "/usr/bin/upkeep-agent", "check-config"); !strings.Contains(out, "warning: there is no user or no group upkeep-metrics") {
		t.Errorf("check-config: %s", out)
	}
}

func TestSystemdCtrlC(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	held, goOn := holds(t, "patch")
	w := watch(t, "run", "patch")
	held()
	says(t, "run patch", 1, "refused: it is running patch #1, and runs one job at a time")
	says(t, "abort", 1, "refused: patch #1 is past its point of no return, step patch")
	before := must(t, "systemctl", "show", "-p", "Before", "upkeep-patch-1-03.service")
	if !strings.Contains(before, service) {
		t.Errorf("when the machine shuts down, the agent does not stop before its command: %s", before)
	}
	if err := w.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	w.ends(130, "upkeep-agent: stopped watching; patch #1 goes on\nTo see it again: sudo upkeep-agent watch\nTo stop it:      sudo upkeep-agent abort\n")
	goOn()
	until(t, "patch #1 has succeeded", func() bool {
		b, _ := os.ReadFile(agentconfig.RunsDir + "/patch-1/run.json")
		return strings.Contains(string(b), `"result": "succeeded"`)
	})
}

// Whoever gives up on an agent that hangs must not find the job running later.
func TestSystemdGivenUp(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	must(t, "systemctl", "kill", "-s", "STOP", service)
	out, code := sh(t, "timeout", "--preserve-status", "-s", "INT", "2", "/usr/bin/upkeep-agent", "run", "patch")
	must(t, "systemctl", "kill", "-s", "CONT", service)
	if code != 130 || !strings.Contains(out, "If patch has not started yet, it will not start any more.") {
		t.Errorf("%d, %s", code, out)
	}
	until(t, "patch #1 has ended", func() bool {
		out, _ := sh(t, "/usr/bin/upkeep-agent", "status")
		return strings.Contains(out, "had stopped waiting before it could begin")
	})
	if _, err := os.Stat(agentconfig.RunsDir + "/patch-1/01.out"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a command ran: %v", err)
	}
}

func TestSystemdAbort(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	held, goOn := holds(t, "drain")
	w := watch(t, "run", "patch")
	held()
	a := watch(t, "abort")
	until(t, "the agent has taken in the abort", func() bool {
		return strings.Contains(jobLog(t, "-n", "20"), "root; step drain finishes its try first")
	})
	goOn()
	a.ends(0, "\npatch #1 aborted after ")
	w.ends(1, "\npatch #1 aborted after ")
	if ran() != "look drain uncordon healthy" {
		t.Errorf("ran %q", ran())
	}
}

func TestSystemdRestart(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	for _, how := range [][]string{{"systemctl", "restart", service}, {"kill", "-KILL", ""}} {
		if how[2] == "" {
			how[2] = strings.TrimSpace(must(t, "systemctl", "show", "-p", "MainPID", "--value", service))
		}
		write(t, play+"ran", "", 0o600)
		held, goOn := holds(t, "patch")
		w := watch(t, "run", "patch")
		held()
		must(t, how...)
		w.ends(2, "upkeep-agent: the agent has stopped answering, as when it restarts; patch #")
		until(t, "the agent answers again", func() bool {
			out, _ := sh(t, "/usr/bin/upkeep-agent", "abort")
			return strings.Contains(out, "point of no return")
		})
		says(t, "status", 0, "Running:  patch #", "\n          step patch since ")
		w = watch(t, "watch")
		until(t, "upkeep-agent watch shows what has happened", func() bool { return strings.Contains(w.said(), "  doing patch\n") })
		goOn()
		w.ends(0, " succeeded after ")
		for _, want := range []string{" the agent is back, and carries on with step patch\n", " step uncordon passed in "} {
			if !strings.Contains(w.said(), want) {
				t.Errorf("upkeep-agent watch does not say %q:\n%s", want, w.said())
			}
		}
		if ran() != "look drain patch uncordon healthy" {
			t.Errorf("%v: ran %q", how, ran())
		}
	}
}

// A script that loops writes 800 MB on a disk of 256 MB, and the agent restarts meanwhile. The script does not notice, and
// what is left is plain text, as much as the limit allows.
func TestSystemdLoop(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	must(t, "systemctl", "stop", service)
	must(t, "mount", "-t", "tmpfs", "-o", "size=256m,mode=0700", "tmpfs", agentconfig.StateDir)
	defer func() {
		must(t, "systemctl", "stop", service)
		must(t, "umount", agentconfig.StateDir)
	}()
	write(t, agentconfig.DefaultPath, serviceConfig+"runs: {max_output: 1MB}\n", 0o640)
	write(t, play+"look", "yes 'before the patch' | head -c 2000000", 0o600)
	write(t, play+"patch", "for i in $(seq 80); do echo \"round $i\"; yes 'the same again' | head -c 10000000 || exit 1; sleep 0.05; done", 0o600)
	must(t, "systemctl", "start", service)
	w := watch(t, "run", "patch")
	dir := agentconfig.RunsDir + "/patch-1/"
	until(t, "the script has written 200 MB", func() bool {
		fi, err := os.Stat(dir + "03.out")
		return err == nil && fi.Size() > 200e6
	})
	must(t, "systemctl", "restart", service)
	w.ends(2, "the agent has stopped answering")
	until(t, "the agent answers again", func() bool { _, code := sh(t, "/usr/bin/upkeep-agent", "status"); return code == 0 })
	w = watch(t, "watch")
	w.ends(0, " its commands wrote more than runs.max_output, 1MB, so 7")
	if !strings.Contains(w.said(), "MB of output was cut here: see runs.max_output]\n") {
		t.Errorf("upkeep-agent watch does not say that lines are missing: %.2000s", w.said())
	}
	var all string
	for _, n := range []string{"01", "02", "03", "04", "05"} {
		b, err := os.ReadFile(dir + n + ".out")
		if err != nil {
			t.Fatal(err)
		}
		all += string(b)
	}
	// The limit, the last 4KB of the first command, and the two lines that say what is missing.
	if len(all) < 1<<20+4<<10 || len(all) > 1<<20+4<<10+300 || strings.Contains(all, "\x00") || strings.Count(all, " of output was cut here") != 2 ||
		!strings.HasPrefix(all, "doing look\nbefore the patch\n") || !strings.HasSuffix(all, "doing uncordon\ndoing healthy\n") {
		t.Errorf("%d bytes are left, ending in %q", len(all), all[max(0, len(all)-200):])
	}

	// And after a month the run goes, but not while it is the job's last one.
	must(t, "touch", "-d", "40 days ago", dir)
	must(t, "systemctl", "restart", service)
	says(t, "run patch", 0)
	if _, err := os.Stat(dir); err != nil {
		t.Error(err)
	}
	must(t, "touch", "-d", "40 days ago", dir)
	must(t, "systemctl", "restart", service)
	until(t, "patch #1 is deleted", func() bool { _, err := os.Stat(dir); return errors.Is(err, os.ErrNotExist) })
	if log := jobLog(t, "UPKEEP_RUN=patch-1", "UPKEEP_JOB=patch"); !strings.Contains(log, "patch-1: deleted, as it is older than runs.keep, 30d\n") {
		t.Errorf("the job log says %q", log)
	}
	says(t, "status", 0, "patch  #2")
}

func TestSystemdBlocked(t *testing.T) {
	needs(t, "agent")
	since := time.Now().Format("2006-01-02 15:04:05.000000")
	setUp(t)
	write(t, play+"patch", "exit 3", 0o600)
	write(t, play+"healthy", "exit 1", 0o600)
	says(t, "run patch", 1, "step patch failed after ", "exit code 3", "\npatch #1 blocked after ")
	says(t, "run patch", 1, "refused: it is blocked since ", "then run upkeep-agent unblock on it, as root")
	says(t, "unblock", 1, "patch #2 started, to unblock the agent, which patch #1 blocked", "the next try is in 1s",
		"\npatch #2 the agent stays blocked: step post-check, try ")
	must(t, "systemctl", "restart", service) // which does not forget it
	says(t, "status", 0, "Running:  nothing\nBlocked:  since ", ", by patch #1: step patch: command 03, /usr/libexec/upkeep-test/do patch: exit code 3\n")
	// The check hangs. Whoever sees that stops it, and the agent stays blocked.
	write(t, play+"healthy", "touch "+play+"held; sleep 1000", 0o600)
	os.Remove(play + "held")
	w := watch(t, "unblock")
	until(t, "the check runs", func() bool { _, err := os.Stat(play + "held"); return err == nil })
	says(t, "status", 0, "Running:  patch #3, to unblock the agent, which patch #1 blocked, since ", "\nBlocked:  since ")
	says(t, "abort", 0, "\npatch #3 the agent stays blocked: aborted by ")
	w.ends(1, "\npatch #3 the agent stays blocked: aborted by ")
	os.Remove(play + "healthy")
	says(t, "unblock", 0, "\npatch #4 the closing check passed, so the agent takes every job again\n")
	os.Remove(play + "patch")
	says(t, "run patch", 0, "\npatch #5 succeeded after ")
	// Whoever searches for patches that succeeded does not find the one that only unblocked.
	for result, want := range map[string]string{"succeeded": "patch-5: ", "unblocked": "patch-4: "} {
		if log := jobLog(t, "UPKEEP_JOB=patch", "UPKEEP_RESULT="+result, "--since", since); !strings.HasPrefix(log, want) || strings.Count(log, "\n") != 1 {
			t.Errorf("%s: %q", result, log)
		}
	}
}

// The agent runs with the service that systemd has read, and that may be an older one than the file on the disk. It says so
// also if it started after the file had changed, and after systemd has read it.
func TestSystemdOlderService(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	serviceFile := "/etc/systemd/system/upkeep-agent.service" // where test/systemd/run.sh put it
	b, err := os.ReadFile(serviceFile)
	if err != nil {
		t.Fatal(err)
	}
	changed := "Changed:  " + serviceFile + " changed, and the agent does not use that yet. To use it: sudo systemctl daemon-reload && sudo upkeep-agent check-config && "
	older := func() bool { out, _ := sh(t, "/usr/bin/upkeep-agent", "status"); return strings.Contains(out, changed) }
	pid := func() string {
		return strings.TrimSpace(must(t, "systemctl", "show", "-p", "MainPID", "--value", service))
	}
	if older() {
		t.Error("it says so at once")
	}
	write(t, serviceFile, string(b)+"# changed\n", 0o644)
	defer func() {
		write(t, serviceFile, string(b), 0o644)
		must(t, "systemctl", "daemon-reload")
		must(t, "systemctl", "restart", service)
	}()
	if !older() {
		t.Error("it does not say that the file has changed")
	}
	was := pid()
	must(t, "kill", "-KILL", was)
	until(t, "the agent is back", func() bool {
		out, _ := sh(t, "/usr/bin/upkeep-agent", "status")
		return pid() != was && strings.Contains(out, "Running:")
	})
	for _, when := range []string{"it started again", "systemd has read the file"} {
		if !older() {
			t.Errorf("after %s, it does not say that it runs with the older service", when)
		}
		must(t, "systemctl", "daemon-reload")
	}
	must(t, "systemctl", "restart", service)
	if older() {
		t.Error("it still says so after the restart")
	}
}

// The agent cannot read back where a run was. Whoever watches hears that, and how it ends.
func TestSystemdUnreadable(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	held, goOn := holds(t, "patch")
	w := watch(t, "run", "patch")
	held()
	must(t, "systemctl", "stop", service)
	w.ends(2, "")
	write(t, agentconfig.RunsDir+"/patch-1/run.json", "{", 0o600)
	must(t, "systemctl", "start", service)
	const why = "the agent restarted and cannot carry on with it: /var/lib/upkeep/runs/patch-1/run.json: it is empty or cut off"
	says(t, "status", 0, "Running:  patch #1\nBlocked:  since ", ", by patch #1: "+why+"\n")
	w = watch(t, "watch")
	until(t, "upkeep-agent watch says why", func() bool { return strings.Contains(w.said(), why+". It waits for the last command to end\n") })
	goOn()
	w.ends(1, "\npatch #1 blocked: "+why+". Look at the machine")
}

// An agent that cannot start says why, and starts by itself once that is repaired.
func TestSystemdCantStart(t *testing.T) {
	needs(t, "agent")
	setUp(t)
	active := func() bool { out, _ := sh(t, "systemctl", "is-active", service); return out == "active\n" }
	for name, c := range map[string]struct{ path, text, repaired, why string }{
		"the config is wrong":   {agentconfig.DefaultPath, strings.Replace(serviceConfig, "upkeep_server:", "upkeep_sever:", 1), serviceConfig, "upkeep_sever"},
		"agent.json is damaged": {agentconfig.StateDir + "/agent.json", "{", `{"format": 1, "numbers": {}}`, "agent.json: it is empty or cut off"},
	} {
		write(t, c.path, c.text, 0o600)
		if out, code := sh(t, "systemctl", "restart", service); code == 0 || active() {
			t.Errorf("%s: it started: %s", name, out)
		}
		says(t, "abort", 2, "the agent does not answer", "See sudo journalctl -t upkeep-agent _UID=0 -n 20")
		if log := jobLog(t, "-p", "err", "-n", "5"); !strings.Contains(log, c.why) {
			t.Errorf("%s: the log says %s", name, log)
		}
		write(t, c.path, c.repaired, 0o600)
		until(t, name+", repaired: the agent runs", active)
	}
	if err := os.Chmod(agentconfig.DefaultPath, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, code := sh(t, "systemctl", "restart", service); code == 0 {
		t.Error("it started with a config that anybody can write")
	}
	if err := os.Chmod(agentconfig.DefaultPath, 0o640); err != nil {
		t.Fatal(err)
	}
	until(t, "the agent runs", active)

	// Its directory is a disk of its own, which cannot be mounted.
	must(t, "systemctl", "stop", service)
	unit := "/etc/systemd/system/var-lib-upkeep.mount"
	write(t, unit, "[Mount]\nWhat=none\nWhere=/var/lib/upkeep\nType=nosuchfs\n", 0o644)
	must(t, "systemctl", "daemon-reload")
	if out, code := sh(t, "systemctl", "start", service); code == 0 || !strings.Contains(out, "dependency") {
		t.Errorf("it started without its disk: %s", out)
	}
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	must(t, "systemctl", "daemon-reload")
	must(t, "systemctl", "start", service)
}

// The machine shuts down under a running command. The agent goes first, so it has not seen the command end.
func TestServiceBeforeShutdown(t *testing.T) {
	needs(t, "agent-before-shutdown")
	setUp(t)
	held, _ := holds(t, "patch")
	w := watch(t, "run", "patch")
	held()
	if err := w.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	must(t, "systemctl", "disable", service)
}

func TestServiceAfterShutdown(t *testing.T) {
	needs(t, "agent-after-shutdown")
	b, err := os.ReadFile(agentconfig.RunsDir + "/patch-1/run.json")
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, `"running": true`) || strings.Contains(s, `"result"`) {
		t.Errorf("the agent went on with it: %s", s)
	}
	must(t, "systemctl", "enable", "--now", service)
	until(t, "the agent is blocked", func() bool {
		out, _ := sh(t, "/usr/bin/upkeep-agent", "run", "patch")
		return strings.Contains(out, "refused: it is blocked since ")
	})
}

const rebootConfig = `
version: 1
agent_name: app01.example.com
upkeep_server: {name: patch01.example.com}
reboot_limit: {min_uptime: 10000d}
jobs:
  patch:
    steps:
      - {name: patch, lease: true, run: [/usr/libexec/upkeep-test/do, patch]}
      - {name: reboot, lease: true, reboot: if_requested}
      - {name: post-check, lease: true, run: [/usr/libexec/upkeep-test/do, healthy], retry: {every: 1s, for: 1m}}
`

// bootUnit gives the container a boot ID of its own, as a machine has: a container has the one of its host. /run is empty
// after a boot.
const bootUnit = `
[Unit]
DefaultDependencies=no
Before=sysinit.target upkeep-agent.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/sh -c 'mkdir -p ` + play + `; cat /proc/sys/kernel/random/uuid >/run/boot-id; mount --bind /run/boot-id /proc/sys/kernel/random/boot_id'
[Install]
WantedBy=sysinit.target
`

// The agent reboots the machine under a job that asks for it. This test ends just before that, or it would go down too.
func TestServiceBeforeReboot(t *testing.T) {
	needs(t, "agent-before-reboot")
	setUp(t)
	write(t, "/etc/systemd/system/upkeep-test-boot.service", bootUnit, 0o644)
	// AlmaLinux keeps the journal in memory unless it finds this directory.
	must(t, "mkdir", "-p", "/var/log/journal")
	must(t, "systemctl", "restart", "systemd-journald.service")
	must(t, "journalctl", "--flush")
	write(t, agentconfig.DefaultPath, rebootConfig, 0o640)
	must(t, "systemctl", "enable", "upkeep-test-boot.service", service)
	must(t, "systemctl", "restart", service)
	write(t, play+"patch", "exit 10", 0o600)
	says(t, "run patch", 0, "step reboot: not rebooted: the machine has been up for ", ", and reboot_limit.min_uptime is 10000d\n",
		"\npatch #1 reboot pending after ")
	says(t, "status", 0, "\nReboot:   pending since ", ", asked for by step patch of patch #1\n")

	_, code := sh(t, "systemctl", "is-active", "systemd-logind.service")
	logind := code == 0
	if logind {
		// Somebody at the console holds one until the reboot. From systemd 257 on, logind refuses root too then.
		write(t, "/etc/polkit-1/rules.d/49-upkeep-test.rules",
			`polkit.addRule(function(a, s) { if (a.id.indexOf("org.freedesktop.login1.inhibit-") == 0) return polkit.Result.YES; });`, 0o644)
		must(t, "systemctl", "restart", "polkit.service")
		must(t, "systemd-run", "--unit=upkeep-test-console", "-p", "User=nobody", "systemd-inhibit", "--what=shutdown", "--who=kabs", "--mode=block", "sleep", "600")
		until(t, "the lock is there", func() bool { return strings.Contains(must(t, "systemd-inhibit", "--list"), "kabs") })
		// A package manager holds such a lock while it installs something.
		lock := osexec.Command("systemd-inhibit", "--what=shutdown", "--who=RPM", "--why=Transaction running", "--mode=block", "sleep", "60")
		if err := lock.Start(); err != nil {
			t.Fatal(err)
		}
		locked := func() bool { return strings.Contains(must(t, "systemd-inhibit", "--list"), "RPM") }
		until(t, "the lock is there", locked)
		says(t, "run patch --ignore-reboot-limit", 0, "ignoring the reboot limit\n", "step reboot: not rebooted: RPM (process ",
			") keeps the machine from shutting down: Transaction running. See systemd-inhibit --list\n")
		_ = lock.Process.Kill()
		_ = lock.Wait()
		until(t, "the lock is gone", func() bool { return !locked() })
	} else { // as in AlmaLinux's container: systemd itself reboots the machine
		says(t, "run patch", 0, "patch #2 reboot pending after ")
	}

	// The patch finds nothing to install this time, and the reboot is still needed.
	held, _ := holds(t, "patch")
	w := watch(t, "run", "patch", "--ignore-reboot-limit")
	held()
	if err := w.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if logind { // a kubelet takes its time, and the agent restarts meanwhile
		write(t, "/etc/systemd/logind.conf.d/upkeep-test.conf", "[Login]\nInhibitDelayMaxSec=20\n", 0o644)
		must(t, "systemctl", "restart", "systemd-logind.service")
		must(t, "systemd-run", "--unit=upkeep-test-kubelet", "systemd-inhibit", "--what=shutdown", "--who=kubelet", "--mode=delay", "sleep", "600")
		must(t, "systemd-run", "--on-active=8s", "--timer-property=AccuracySec=100ms", "systemctl", "restart", service)
	}
	must(t, "systemd-run", "--on-active=2s", "--timer-property=AccuracySec=100ms", "touch", play+"go")
}

func TestServiceAfterReboot(t *testing.T) {
	needs(t, "agent-after-reboot")
	until(t, "patch #3 has ended", func() bool {
		out, _ := sh(t, "/usr/bin/upkeep-agent", "status")
		return strings.Contains(out, "patch  #3")
	})
	out := must(t, "/usr/bin/upkeep-agent", "status")
	if !strings.Contains(out, "  succeeded") || strings.Contains(out, "Reboot:") || ran() != "healthy" {
		t.Errorf("after the boot it ran %q\n%s", ran(), out)
	}
	log := jobLog(t, "UPKEEP_RUN=patch-3")
	for _, want := range []string{"step reboot: the agent asks systemd to reboot the machine, because step patch of patch #1 asked for it. The run goes on after the boot\n",
		"the agent is back after a reboot\n", "step reboot: the machine was back after ", "patch-3: succeeded after "} {
		if !strings.Contains(log, want) {
			t.Errorf("the job log does not say %q:\n%s", want, log)
		}
	}
	if strings.Count(log, "the agent asks systemd to reboot") != 1 {
		t.Errorf("it asked more than once:\n%s", log)
	}
	// Where logind did it, the agent restarted while that waited for the kubelet. From systemd 257 on it refuses, because of
	// the lock at the console, and systemd itself does not wait.
	version := 0
	if _, err := fmt.Sscanf(must(t, "systemctl", "--version"), "systemd %d", &version); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/etc/systemd/logind.conf.d/upkeep-test.conf"); err == nil && version < 257 &&
		!strings.Contains(log, "the agent is back, and carries on with step reboot\n") {
		t.Errorf("the agent did not restart during the shutdown:\n%s", log)
	}
}
