package durable

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A link where the temporary file goes is never followed: whoever put it there would get the data, and the owner.
func TestWriteFileLink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.key")
	target := filepath.Join(dir, "elsewhere")
	os.WriteFile(target, []byte("theirs"), 0o644)
	if err := os.Symlink(target, path+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := WriteFile(path, []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(target); string(data) != "theirs" {
		t.Fatalf("the link's target has %q", data)
	}
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("in its place there is %v, %v", fi, err)
	}
}

// A key is private from its first moment, also when a temporary file with another mode was left where it is made.
func TestWriteFileLeftover(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.key")
	os.WriteFile(path+".tmp", []byte("left"), 0o644)
	was, err := os.Open(path + ".tmp") // whoever has it open
	if err != nil {
		t.Fatal(err)
	}
	defer was.Close()
	if err := WriteFile(path, []byte("a key")); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("the key has mode %v, %v", fi.Mode(), err)
	}
	b := make([]byte, 10)
	if n, _ := was.Read(b); string(b[:n]) != "left" {
		t.Errorf("whoever had the leftover open reads %q", b[:n])
	}
}

func TestWriteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for _, data := range []string{"one", "two"} {
		if err := WriteFile(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path)
		if got, _ := os.ReadFile(path); err != nil || string(got) != data || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%q %v %v", got, fi.Mode(), err)
		}
	}
	if _, err := os.Lstat(path + ".tmp"); err == nil {
		t.Fatal("the temporary file is left")
	}
}

func TestWriteReadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "machines")
	old := syscall.Umask(0o077) // as in the agent's service
	defer syscall.Umask(old)
	if err := WriteReadable(path, []byte("agent a.example.com none")); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("%v %v", fi, err)
	}
}
