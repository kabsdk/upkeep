package agentconfig

import (
	"io/fs"
	"strings"
	"testing"
)

// The file that a "#!" line gives to its interpreter is run before the script itself. So it has to be a file that only root can
// write, as the program after env has.
func TestInterpretersArgument(t *testing.T) {
	m := machineFS()
	m.script("/usr/bin/bash", "\x7fELF").script("/usr/bin/nice", "\x7fELF")
	m.add("/srv/shared/lib.sh", fakeEntry{mode: 0o777, uid: 1000})
	m.add("/usr/lib/job/lib.sh", fakeEntry{mode: 0o644})
	m.script("/usr/lib/job/theirs", "#!/srv/shared/lib.sh\n")
	for line, want := range map[string]string{
		"#!/usr/bin/bash /srv/shared/lib.sh":           "the file its #! line gives to /usr/bin/bash, /srv/shared/lib.sh belongs to user 1000; it must belong to root",
		"#!/usr/bin/nice /srv/shared/lib.sh":           "/srv/shared/lib.sh belongs to user 1000",
		"#!/usr/bin/nice /usr/lib/job/theirs":          "/usr/lib/job/theirs: its interpreter /srv/shared/lib.sh belongs to user 1000",
		"#!/usr/bin/bash /usr/lib/job/none":            "/usr/lib/job/none does not exist",
		"#!/usr/bin/bash /usr/lib/job/lib.sh":          "", // it is read and not run, so it need not be executable
		"#!/usr/bin/bash -eu":                          "",
		"#!/usr/bin/bash --rcfile=/srv/shared/lib.sh":  "the file its #! line gives to /usr/bin/bash, /srv/shared/lib.sh belongs to user 1000",
		"#!/usr/bin/bash --rcfile=/usr/lib/job/lib.sh": "",
		"#!/usr/bin/bash":                              "",
	} {
		m.script(checkedJob, line+"\n")
		r := Check(withRun(t, "["+checkedJob+"]"), m.files())
		if want == "" && (!r.OK() || len(r.Warnings) > 0) || want != "" && (len(r.Problems) != 1 || !strings.Contains(r.Problems[0].Msg, want)) {
			t.Errorf("%s: %v, %v; want %q", line, r.Problems, r.Warnings, want)
		}
	}
}

// Whatever a command's program is, an argument that is a file which others than root can write gets a warning: the program may
// run it. No list of names has all programs that do, and a script outside the system's directories may have any name, as the
// python3 of pyenv has.
func TestArgumentThatOthersWrite(t *testing.T) {
	m := machineFS()
	m.script("/usr/bin/bash", "\x7fELF")
	m.script("/opt/pyenv/shims/python3", "#!/usr/bin/bash\n").script("/usr/bin/play", "\x7fELF")
	m.add("/srv/backup.py", fakeEntry{mode: 0o644, uid: 1000}).add("/srv/group.yml", fakeEntry{mode: 0o664}).add("/srv/a b", fakeEntry{mode: 0o666})
	m.add("/srv/roots.yml", fakeEntry{mode: 0o644}).add("/srv/su", fakeEntry{mode: fs.ModeSetuid | 0o755})
	m.add("/srv/theirs", fakeEntry{mode: fs.ModeDir | 0o755, uid: 1000}).add("/srv/theirs/roots.yml", fakeEntry{mode: 0o644})
	for args, want := range map[string]string{
		"/opt/pyenv/shims/python3, /srv/backup.py": "/srv/backup.py, which is an argument of /opt/pyenv/shims/python3: /srv/backup.py belongs to user 1000; it must belong to root. ",
		"/usr/bin/play, /srv/group.yml":            "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, -i, /srv/group.yml":        "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, --file=/srv/group.yml":     "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, /srv/group.yml --now":      "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, -i/srv/group.yml":          "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, --set=a=/srv/group.yml":    "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, --vars=@/srv/group.yml":    "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, '@/srv/group.yml'":         "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, 'file:///srv/group.yml'":   "/srv/group.yml is writable by its group (mode 0664)",
		"/usr/bin/play, -i/srv/roots.yml":          "",
		"/usr/bin/play, /srv/a b":                  `replace "/srv/a b", which`,
		"/usr/bin/play, /srv/theirs/roots.yml":     "directory /srv/theirs belongs to user 1000",
		"/usr/bin/play, /srv/roots.yml":            "",
		"/usr/bin/play, --as, /srv/su":             "", // others cannot write it, and that is all that this is about
		"/usr/bin/play, /srv/theirs":               "", // a directory
		"/usr/bin/play, /srv/theirs/none":          "", // the job may make it
		"/usr/bin/play, srv/group.yml":             "",
	} {
		r := Check(withRun(t, "["+args+"]"), m.files())
		if !r.OK() || want == "" && len(r.Warnings) > 0 ||
			want != "" && (len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0].Msg, want) || !strings.HasPrefix(r.Warnings[0].Msg, "others than root can write or replace ")) {
			t.Errorf("[%s]: %v, %v; want the warning %q", args, r.Problems, r.Warnings, want)
		}
	}
}

// The usual interpreters and launchers are refused under the names that distributions give them.
func TestUsualNames(t *testing.T) {
	for prog, refused := range map[string]bool{"node-20": true, "node20": true, "python3.13t": true, "python3.12-dbg": true, "bash-static": true, "ksh93": true,
		"zsh-5.9": true, "pkexec": true, "run0": true, "fakeroot": true, "numactl": true, "nodetool": false, "shasum": false, "sha256sum": false, "phpunit": false, "ssh": false} {
		m := machineFS()
		m.script("/usr/bin/"+prog, "\x7fELF")
		r := Check(withRun(t, "[/usr/bin/"+prog+", x]"), m.files())
		if got := len(r.Problems) == 1 && strings.Contains(r.Problems[0].Msg, "the agent cannot check that"); got != refused || r.OK() == refused {
			t.Errorf("%s: %v; want refused %v", prog, r.Problems, refused)
		}
	}
}
