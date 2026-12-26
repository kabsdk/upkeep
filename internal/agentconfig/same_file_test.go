package agentconfig

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// swapFS puts another file at path when it is looked at by name for the nth time.
type swapFS struct {
	FS
	path, with string
	n          int
}

func (s *swapFS) Lstat(name string) (fs.FileInfo, error) {
	if name == s.path {
		if s.n--; s.n == 0 {
			if err := os.Rename(s.with, s.path); err != nil {
				return nil, err
			}
		}
	}
	return s.FS.Lstat(name)
}

// twoFiles makes two files in a directory of the test's own: one that only its owner can write, and one that others can too.
func twoFiles(t *testing.T, owned, others string) (dir, ownedPath, othersPath string) {
	t.Helper()
	dir = t.TempDir()
	ownedPath, othersPath = filepath.Join(dir, "owned"), filepath.Join(dir, "others")
	if err := os.WriteFile(ownedPath, []byte(owned), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(othersPath, []byte(others), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(othersPath, 0o666); err != nil {
		t.Fatal(err)
	}
	return dir, ownedPath, othersPath
}

// The config that is used is the one whose owner and mode were checked: the same open file.
func TestConfigCheckedIsConfigRead(t *testing.T) {
	dir, owned, path := twoFiles(t, "agent_name: roots.own.example.com\n", "agent_name: writable.by.others.example.com\n")
	defer func(p string) { installedPath = p }(installedPath)
	installedPath = path
	f := Files{FS: &swapFS{FS: OS, path: path, with: owned, n: 1}, Owner: uint32(os.Getuid()), Top: dir}
	refused := false
	for _, p := range CheckFile(path, f).Problems {
		refused = refused || strings.Contains(p.Msg, "refuses to start with a config")
	}
	if !refused {
		t.Error("it uses the content of a file that others could write, after checking another file")
	}
}

// The same for a key or the list of machines.
func TestFileCheckedIsFileRead(t *testing.T) {
	dir, path, others := twoFiles(t, "checked", "not checked")
	f := Files{FS: &swapFS{FS: OS, path: path, with: others, n: 2}, Owner: uint32(os.Getuid()), Top: dir}
	b, err := f.ReadKey(path)
	if err == nil && string(b) == "not checked" {
		t.Error("it read a file that others can write, after checking another one")
	}
	f = Files{FS: OS, Owner: uint32(os.Getuid()), Top: dir}
	if b, err := f.ReadKey(path); err == nil && string(b) == "not checked" {
		t.Error("it read a file that others can write")
	}
}

// The installed config may not be a symbolic link. A draft may, with a warning, and is read through it. Neither is ever a named
// pipe, which nothing may wait for.
func TestConfigThatIsALink(t *testing.T) {
	dir, owned, _ := twoFiles(t, base, "")
	link, pipe := filepath.Join(dir, "agent.yaml"), filepath.Join(dir, "pipe")
	if err := os.Symlink(owned, link); err != nil {
		t.Fatal(err)
	}
	f := Files{FS: OS, Owner: uint32(os.Getuid()), Top: dir}
	defer func(p string) { installedPath = p }(installedPath)
	for _, installed := range []bool{true, false} {
		installedPath = "/etc/upkeep/agent.yaml"
		if installed {
			installedPath = link
		}
		r := CheckFile(link, f)
		found := r.Warnings
		if installed {
			found = r.Problems
		}
		said := false
		for _, p := range found {
			said = said || strings.Contains(p.Msg, link+" is a symbolic link; the agent refuses to start")
		}
		if !said || r.Config == nil {
			t.Errorf("installed %v: %v, warnings %v, config %v", installed, r.Problems, r.Warnings, r.Config)
		}
	}
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := CheckFile(pipe, f); r.NotRead == nil || !strings.Contains(r.NotRead.Error(), "is not a regular file") {
		t.Errorf("a named pipe: %v", r.NotRead)
	}
}
