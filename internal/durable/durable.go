// Package durable writes files that the agent must find again after a crash or a power cut.
package durable

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// ReadJSON reads a file that WriteJSON wrote. It refuses a field that v does not have: a newer agent may have written something
// that this one would lose, such as a lease.
func ReadJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return DecodeJSON(path, b, v)
}

// DecodeJSON reads b, which was read from path, as ReadJSON does.
func DecodeJSON(path string, b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	err := d.Decode(v)
	if err == nil {
		if _, more := d.Token(); more != io.EOF {
			err = errors.New("there is more after its end")
		}
	} else if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = errors.New("it is empty or cut off")
	}
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// WriteJSON writes v as WriteFile does.
func WriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(path, append(b, '\n'))
}

// WriteFile writes a file that is either there with all of its data or not there, whenever the machine goes down. If
// there was one, it stays until the new one is complete. Only its owner can read it.
func WriteFile(path string, data []byte) error { return WriteFileFor(path, data, -1) }

// WriteFileFor is WriteFile for the user uid, who owns the file from the start. With -1 it is the caller's.
func WriteFileFor(path string, data []byte, uid int) error { return write(path, data, uid, -1, 0o600) }

// WriteReadable is WriteFile for a file that everybody may read, such as the list of machines.
func WriteReadable(path string, data []byte) error { return write(path, data, -1, -1, 0o644) }

// WriteForGroup is WriteFile for a file that the group gid may read too.
func WriteForGroup(path string, data []byte, gid int) error { return write(path, data, -1, gid, 0o640) }

func write(path string, data []byte, uid, gid int, perm os.FileMode) error {
	tmp := path + ".tmp"
	// One that is left there goes, or a link, but no directory: a new file has the owner and the mode that a key needs from
	// its first moment.
	if err := syscall.Unlink(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return &os.PathError{Op: "unlink", Path: tmp, Err: err}
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if uid >= 0 || gid >= 0 {
		err = f.Chown(uid, gid)
	}
	if err == nil && perm != 0o600 {
		err = f.Chmod(perm) // whatever the umask
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return Sync(filepath.Dir(path))
}

// Sync waits until a file, or the names in a directory, are on the disk.
func Sync(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
