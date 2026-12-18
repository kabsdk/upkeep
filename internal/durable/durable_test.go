package durable

import (
	"os"
	"path/filepath"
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
	if err := WriteFile(path, []byte("secret")); err == nil {
		t.Fatal("wrote through a link")
	}
	if data, _ := os.ReadFile(target); string(data) != "theirs" {
		t.Fatalf("the link's target has %q", data)
	}
	if _, err := os.Lstat(path); err == nil {
		t.Fatal("the link was renamed into place")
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
