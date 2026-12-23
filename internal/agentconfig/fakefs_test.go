package agentconfig

import (
	"io/fs"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

// fakeFS is a file system for tests: paths to entries. Directories that aren't listed don't exist.
type fakeFS map[string]fakeEntry

type fakeEntry struct {
	mode fs.FileMode
	uid  uint32
	link string // for a symbolic link
	head string // the start of a file, for "#!" lines
}

// newFS makes a file system where every listed file exists, owned by root, with every directory above it root's and
// mode 0755.
func newFS(files map[string]fs.FileMode) fakeFS {
	m := fakeFS{"/": {mode: fs.ModeDir | 0o755}}
	for p, mode := range files {
		m.add(p, fakeEntry{mode: mode})
	}
	return m
}

// add puts an entry at p, and root-owned 0755 directories above it where there are none.
func (m fakeFS) add(p string, e fakeEntry) fakeFS {
	m[p] = e
	for d := filepath.Dir(p); d != "/"; d = filepath.Dir(d) {
		if _, ok := m[d]; !ok {
			m[d] = fakeEntry{mode: fs.ModeDir | 0o755}
		}
	}
	return m
}

func (m fakeFS) link(p, target string) fakeFS {
	return m.add(p, fakeEntry{mode: fs.ModeSymlink | 0o777, link: target})
}

func (m fakeFS) Lstat(name string) (fs.FileInfo, error) {
	e, ok := m[name]
	if !ok {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: fs.ErrNotExist}
	}
	return fakeInfo{name: filepath.Base(name), e: e}, nil
}

func (m fakeFS) Readlink(name string) (string, error) {
	e, ok := m[name]
	if !ok || e.mode&fs.ModeSymlink == 0 {
		return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
	}
	return e.link, nil
}

func (m fakeFS) ReadHead(name string, n int) ([]byte, fs.FileInfo, error) {
	e, ok := m[name]
	if !ok || !e.mode.IsRegular() {
		return nil, nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	return []byte(e.head[:min(n, len(e.head))]), fakeInfo{name: filepath.Base(name), e: e}, nil
}

// script puts a root-owned 0755 file at p that starts with head.
func (m fakeFS) script(p, head string) fakeFS {
	return m.add(p, fakeEntry{mode: 0o755, head: head})
}

func (m fakeFS) files() Files {
	return Files{FS: m, Owner: 0, Top: "/", Now: func() time.Time { return identitytest.Now }}
}

type fakeInfo struct {
	name string
	e    fakeEntry
}

func (i fakeInfo) Name() string       { return i.name }
func (i fakeInfo) Size() int64        { return 0 }
func (i fakeInfo) Mode() fs.FileMode  { return i.e.mode }
func (i fakeInfo) ModTime() time.Time { return time.Time{} }
func (i fakeInfo) IsDir() bool        { return i.e.mode.IsDir() }
func (i fakeInfo) Sys() any           { return &syscall.Stat_t{Uid: i.e.uid} }
