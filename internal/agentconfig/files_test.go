package agentconfig

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const script = "/usr/libexec/upkeep/jobs/dnf-patch"

func TestTrusted(t *testing.T) {
	tests := []struct {
		name string
		fs   fakeFS
		path string
		kind kind
		want string // a part of the error; "" for none
	}{
		{"a root-owned script", newFS(map[string]fs.FileMode{script: 0o755}), script, executable, ""},
		{"read and execute only", newFS(map[string]fs.FileMode{script: 0o500}), script, executable, ""},
		{"missing", newFS(nil), script, executable, "/usr/libexec/upkeep/jobs/dnf-patch: /usr doesn't exist"},
		{"relative", newFS(nil), "jobs/dnf-patch", executable, "isn't an absolute path"},
		{"writable by its group", newFS(map[string]fs.FileMode{script: 0o775}), script, executable,
			"is writable by its group (mode 0775)"},
		{"writable by others", newFS(map[string]fs.FileMode{script: 0o757}), script, executable,
			"is writable by others"},
		{"not executable", newFS(map[string]fs.FileMode{script: 0o644}), script, executable, "isn't executable"},
		{"setuid", newFS(map[string]fs.FileMode{script: fs.ModeSetuid | 0o755}), script, executable,
			"has the setuid or setgid bit (mode 4755)"},
		{"a directory", newFS(map[string]fs.FileMode{script: fs.ModeDir | 0o755}), script, executable,
			"isn't a regular file"},
		{"someone else's file", newFS(nil).add(script, fakeEntry{mode: 0o755, uid: 1000}), script, executable,
			"belongs to user 1000; it must belong to root"},
		{"someone else's directory",
			newFS(map[string]fs.FileMode{script: 0o755}).add("/usr/libexec/upkeep", fakeEntry{mode: fs.ModeDir | 0o755, uid: 1000}),
			script, executable, "directory /usr/libexec/upkeep belongs to user 1000"},
		{"a directory others can write",
			newFS(map[string]fs.FileMode{script: 0o755}).add("/usr/libexec/upkeep/jobs", fakeEntry{mode: fs.ModeDir | 0o777}),
			script, executable, "directory /usr/libexec/upkeep/jobs is writable by its group and others"},
		{"a sticky /tmp is still writable by others",
			newFS(map[string]fs.FileMode{"/tmp/x": 0o755}).add("/tmp", fakeEntry{mode: fs.ModeDir | fs.ModeSticky | 0o777}),
			"/tmp/x", executable, "directory /tmp is writable by its group and others (mode 1777)"},
		{".. after a link is taken from the link's target, as the kernel does",
			newFS(map[string]fs.FileMode{"/opt/evil": 0o755, "/home/u/evil": 0o755}).
				add("/home/u", fakeEntry{mode: fs.ModeDir | 0o777}).
				link("/opt/link", "/home/u/sub").add("/home/u/sub", fakeEntry{mode: fs.ModeDir | 0o755}).
				link(script, "/opt/link/../evil"),
			script, executable, "directory /home/u is writable"},
		{"a link to a directory, then ..",
			newFS(map[string]fs.FileMode{"/usr/libexec/upkeep/jobs/x": 0o755}).
				link("/usr/libexec/upkeep/dir", "jobs").add("/srv/x", fakeEntry{mode: 0o755}),
			"/usr/libexec/upkeep/dir/../jobs/x", executable, ""},
		{"a path with a trailing slash is a directory", newFS(map[string]fs.FileMode{script: 0o755}),
			"/usr/libexec/upkeep/jobs/", executable, "isn't a regular file"},
		{"an interpreter others can write",
			newFS(nil).script(script, "#!/opt/venv/bin/python -u\n").script("/opt/venv/bin/python", "\x7fELF").
				add("/opt/venv", fakeEntry{mode: fs.ModeDir | 0o777}),
			script, executable, "its interpreter /opt/venv/bin/python: directory /opt/venv is writable"},
		{"a relative interpreter", newFS(nil).script(script, "#!python\n"), script, executable,
			"names python, which isn't an absolute path"},
		{"an empty #! line", newFS(nil).script(script, "#!\n"), script, executable, "its #! line is empty"},
		{"a #! line with a carriage return", newFS(nil).script(script, "#!/bin/sh\r\n").script("/bin/sh", "\x7fELF"),
			script, executable, "its #! line has a control character, such as the carriage return"},
		{"a #! line too long to read", newFS(nil).script(script, "#!/bin/"+strings.Repeat("s", 300)), script, executable,
			"its #! line is longer than 254 bytes"},
		{"an interpreter and its argument", newFS(nil).script(script, "#!/bin/sh  -e  \n").script("/bin/sh", "\x7fELF"),
			script, executable, ""},
		{"a root-owned interpreter", newFS(nil).script(script, "#!/bin/sh\n").script("/bin/sh", "\x7fELF"),
			script, executable, ""},
		{"env and a program on the units' PATH",
			newFS(nil).script(script, "#!/usr/bin/env python3\n").script("/usr/bin/env", "\x7fELF").
				script("/usr/local/bin/python3", "\x7fELF").add("/usr/local/bin", fakeEntry{mode: fs.ModeDir | 0o775}),
			script, executable, "env would look in /usr/local/bin, and directory /usr/local/bin is writable by its group"},
		{"env and a writable directory env looks in before the program's",
			newFS(nil).script(script, "#!/usr/bin/env python3\n").script("/usr/bin/env", "\x7fELF").
				script("/usr/bin/python3", "\x7fELF").add("/usr/local/bin", fakeEntry{mode: fs.ModeDir | fs.ModeSetgid | 0o775}),
			script, executable, "its #! line runs python3 through env: env would look in /usr/local/bin, and directory " +
				"/usr/local/bin is writable by its group (mode 2775)"},
		{"env and a program found after directories that aren't there",
			fakeFS{"/": {mode: fs.ModeDir | 0o755}}.script(script, "#!/usr/bin/env python3\n").
				script("/usr/bin/env", "\x7fELF").script("/usr/bin/python3", "\x7fELF"),
			script, executable, ""},
		{"env with an option and its program in one name",
			newFS(nil).script(script, "#!/usr/bin/env python3 -u\n").script("/usr/bin/env", "\x7fELF"),
			script, executable, "the kernel passes that to env as one name"},
		{"env with no program", newFS(nil).script(script, "#!/usr/bin/env\n").script("/usr/bin/env", "\x7fELF"),
			script, executable, "it names no program"},
		{"env under another name",
			newFS(nil).script(script, "#!/usr/local/sbin/e python3\n").script("/usr/bin/env", "\x7fELF").
				link("/usr/local/sbin/e", "/usr/bin/env"),
			script, executable, "there is no python3 on the units' PATH"},
		{"a link to a file, with a slash after it",
			newFS(map[string]fs.FileMode{"/usr/bin/true": 0o755}).link("/usr/bin/t", "true"),
			"/usr/bin/t/", executable, "/usr/bin/true isn't a directory"},
		{"env and a program not on the PATH",
			newFS(nil).script(script, "#!/usr/bin/env python3\n").script("/usr/bin/env", "\x7fELF"),
			script, executable, "there is no python3 on the units' PATH"},
		{"env with an option", newFS(nil).script(script, "#!/usr/bin/env -S python3 -u\n").script("/usr/bin/env", "\x7fELF"),
			script, executable, "gives env an option (-S)"},
		{"interpreters too deep",
			newFS(nil).script("/a", "#!/b\n").script("/b", "#!/c\n").script("/c", "#!/d\n").script("/d", "#!/e\n").
				script("/e", "#!/f\n").script("/f", "\x7fELF"),
			"/a", executable, "more than 4 interpreters deep"},
		{"a name with a space at the end", newFS(nil), "/usr/bin/gnutrue ", executable, `"/usr/bin/gnutrue "`},
		{"a link in the same directory",
			newFS(map[string]fs.FileMode{"/usr/bin/python3.12": 0o755}).link("/usr/bin/python3", "python3.12"),
			"/usr/bin/python3", executable, ""},
		{"merged /usr: /bin is a link",
			newFS(map[string]fs.FileMode{"/usr/bin/true": 0o755}).link("/bin", "usr/bin"),
			"/bin/true", executable, ""},
		{"a link to a file in a directory others can write",
			newFS(map[string]fs.FileMode{"/opt/evil/x": 0o755}).
				add("/opt/evil", fakeEntry{mode: fs.ModeDir | 0o777}).link(script, "/opt/evil/x"),
			script, executable, "directory /opt/evil is writable"},
		{"a link to a directory someone else owns",
			newFS(map[string]fs.FileMode{"/home/u/jobs/dnf-patch": 0o755}).
				add("/home/u", fakeEntry{mode: fs.ModeDir | 0o755, uid: 1000}).
				link("/usr/libexec/upkeep", "/home/u"),
			script, executable, "directory /home/u belongs to user 1000"},
		{"a loop of links", newFS(nil).link("/a", "/b").link("/b", "/a"), "/a", executable,
			"more than 40 symbolic links"},
		{"a link to nothing", newFS(nil).link(script, "/nowhere"), script, executable, "doesn't exist"},
		{"a key readable by root only", newFS(map[string]fs.FileMode{"/etc/upkeep/tls/agent.key": 0o600}),
			"/etc/upkeep/tls/agent.key", private, ""},
		{"a key its group can read", newFS(map[string]fs.FileMode{"/etc/upkeep/tls/agent.key": 0o640}),
			"/etc/upkeep/tls/agent.key", private, "can be read or written by its group (mode 0640)"},
		{"a key anyone can read", newFS(map[string]fs.FileMode{"/etc/upkeep/tls/agent.key": 0o644}),
			"/etc/upkeep/tls/agent.key", private, "its group and others"},
		{"a certificate anyone can read", newFS(map[string]fs.FileMode{"/etc/upkeep/tls/ca.pem": 0o644}),
			"/etc/upkeep/tls/ca.pem", readable, ""},
		{"a certificate its group can write", newFS(map[string]fs.FileMode{"/etc/upkeep/tls/ca.pem": 0o664}),
			"/etc/upkeep/tls/ca.pem", readable, "writable by its group"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fs.files().trusted(tc.path, tc.kind)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("got %v, want no error", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestTrustedMissingIsNotExist(t *testing.T) {
	err := newFS(nil).files().trusted("/etc/upkeep/tls/ca.pem", readable)
	if !errors.Is(err, errNotExist) {
		t.Fatalf("got %v, want errNotExist", err)
	}
}

// TestTrustedNoTop: a Files with no Top checks every directory, so its zero value fails closed.
func TestTrustedNoTop(t *testing.T) {
	m := newFS(map[string]fs.FileMode{script: 0o755}).add("/usr/libexec", fakeEntry{mode: fs.ModeDir | 0o777})
	if err := (Files{FS: m}).trusted(script, executable); err == nil {
		t.Fatal("a directory others can write was accepted with no Top")
	}
}

func TestTrustedTop(t *testing.T) {
	// Above Top, directories are walked and not checked.
	m := newFS(map[string]fs.FileMode{"/home/u/t/x": 0o755}).add("/home", fakeEntry{mode: fs.ModeDir | 0o777})
	f := Files{FS: m, Top: "/home/u/t"}
	if err := f.trusted("/home/u/t/x", executable); err != nil {
		t.Fatal(err)
	}
	// At and below Top they are.
	m.add("/home/u/t", fakeEntry{mode: fs.ModeDir | 0o777})
	if err := f.trusted("/home/u/t/x", executable); err == nil {
		t.Fatal("a directory others can write at Top was accepted")
	}
}

// TestTrustedOnDisk checks the real file system, as the agent does, in a directory the test owns.
func TestTrustedOnDisk(t *testing.T) {
	dir := t.TempDir()
	f := Files{FS: OS, Owner: uint32(os.Getuid()), Top: dir}
	p := filepath.Join(dir, "job")
	if err := os.WriteFile(p, []byte("\x7fELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.trusted(p, executable); err != nil {
		t.Fatalf("a script only its owner can write: %v", err)
	}
	if err := os.Symlink("job", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := f.trusted(filepath.Join(dir, "link"), executable); err != nil {
		t.Fatalf("a link to it: %v", err)
	}
	// The reviewer's case: a link whose target has ".." after another link. The walk must check the file the kernel
	// runs, which filepath.EvalSymlinks finds the same way.
	for _, d := range []string{"opt", "home/u/sub"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "home/u/evil"), []byte("\x7fELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "home/u/sub"), filepath.Join(dir, "opt/link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"/opt/link/../evil", filepath.Join(dir, "x")); err != nil { // not Join: it cleans ".."
		t.Fatal(err)
	}
	real, _, err := f.resolve(filepath.Join(dir, "x"), false)
	want, _ := filepath.EvalSymlinks(filepath.Join(dir, "x"))
	if err != nil || real != want {
		t.Fatalf("resolved to %s, %v; the kernel runs %s", real, err, want)
	}
	if err := os.Chmod(filepath.Join(dir, "home/u"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := f.trusted(filepath.Join(dir, "x"), executable); err == nil || !strings.Contains(err.Error(), "home/u is writable") {
		t.Fatalf("a file in a directory others can write, through a link and ..: got %v", err)
	}
	if err := os.Chmod(p, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := f.trusted(filepath.Join(dir, "link"), executable); err == nil ||
		!strings.Contains(err.Error(), "writable by its group") {
		t.Fatalf("a script its group can write, through a link: got %v", err)
	}
}

func TestWritableFile(t *testing.T) {
	m := newFS(map[string]fs.FileMode{
		"/var/lib/upkeep/jobs.log":   0o640,
		"/var/lib/upkeep/fifo":       fs.ModeNamedPipe | 0o600,
		"/var/lib/upkeep/disk":       fs.ModeDevice | 0o600,
		"/var/lib/upkeep/dir":        fs.ModeDir | 0o755,
		"/run/upkeep/agent.sock":     fs.ModeSocket | 0o600,
		"/var/lib/upkeep/other/x":    0o644,
		"/var/lib/upkeep/a-file.log": 0o640,
	}).link("/var/lib/upkeep/dangling.log", "/etc/cron.d/evil").
		link("/var/lib/upkeep/to-file.log", "jobs.log").
		link("/var/lib/upkeep-link", "/var/lib/upkeep")
	tests := []struct {
		path string
		want fs.FileMode
		err  string
	}{
		{"/var/lib/upkeep/jobs.log", 0, ""},
		{"/var/lib/upkeep/new.log", 0, ""},
		{"/var/lib/upkeep/missing/new.log", 0, ""},
		{"/var/lib/upkeep-link/jobs.log", 0, ""}, // a link on the way is followed and checked, as the kernel does
		{"/run/upkeep/agent.sock", fs.ModeSocket, ""},
		{"/var/lib/upkeep/fifo", 0, "is a named pipe, not a regular file"},
		{"/var/lib/upkeep/disk", 0, "is a block device, not a regular file"},
		{"/var/lib/upkeep/dir", 0, "is a directory, not a regular file"},
		{"/var/lib/upkeep/a-file.log", fs.ModeSocket, "is a regular file, not a socket"},
		{"/var/lib/upkeep/dangling.log", 0, "is a symbolic link"},
		{"/var/lib/upkeep/to-file.log", 0, "is a symbolic link"},
		{"/var/lib/upkeep/", 0, "doesn't end in a file name"},
	}
	for _, tc := range tests {
		err := m.files().writableFile(tc.path, tc.want)
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: got %v, want %q", tc.path, err, tc.err)
		}
	}
}

func TestWritableFileOnDisk(t *testing.T) {
	if fi, err := os.Lstat("/dev/null"); err != nil || fi.Mode()&fs.ModeCharDevice == 0 {
		t.Skip("no /dev/null")
	}
	if err := Machine.writableFile("/dev/null", 0); err == nil || !strings.Contains(err.Error(), "is a character device") {
		t.Errorf("/dev/null: got %v", err)
	}
	if err := Machine.writableFile("/etc/passwd", fs.ModeSocket); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Errorf("/etc/passwd: got %v", err)
	}
}
