package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/kabsdk/upkeep/internal/local"
	"github.com/kabsdk/upkeep/internal/server"
	"github.com/kabsdk/upkeep/internal/setup"
)

// thisMachine is what key and add work on. Tests replace it.
var thisMachine = func() (setup.Machine, error) {
	a, ok := serverAccount()
	if !ok {
		return setup.Machine{}, fmt.Errorf("there is no user %s, which the service runs as and whose the key is: make it, a system user and group "+
			"with no shell and no home", server.User)
	}
	m := setup.Server(installed, a.uid)
	m.Files = checking()
	m.Reread = func() error { return reread(a.uid) }
	m.Goes = func() ([]string, error) { return goesBy(a.uid) }
	return m, nil
}

const rereadWithin = 30 * time.Second

var errSilent = errors.New("it doesn't answer. See systemctl status upkeep-server: it may be starting, or can't")

// reread has the server that runs on this machine, as the user uid, read its list of machines now, and waits until it goes by it.
func reread(uid uint32) error { return askServer(uid, http.MethodPost, server.ListPath, nil) }

// goesBy are the agents whose keys that server goes by now.
func goesBy(uid uint32) ([]string, error) {
	var is server.ListGoes
	if err := askServer(uid, http.MethodGet, server.GoesByPath, &is); err != nil {
		return nil, err
	}
	for i, name := range is.Agents { // that user's program says it, and root's terminal gets it
		is.Agents[i] = printable(name)
	}
	return is.Agents, nil
}

// askServer asks that server something on the socket that it has for root. The answer goes to is, unless that is nil.
func askServer(uid uint32, method, path string, is any) error {
	login, err := local.Login("self")
	if err != nil {
		login = "" // the server's record then says root, and not who that was
	}
	c := http.Client{Timeout: rereadWithin, Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, "unix", socket)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return nil, errSilent
		} else if err != nil {
			return nil, err
		}
		// Its directory is that user's, who could have put a way to another program's socket there.
		if cred, err := local.Peer(conn.(*net.UnixConn)); err != nil || cred.Uid != uid {
			conn.Close()
			return nil, fmt.Errorf("at %s another program answers", socket)
		}
		return conn, nil
	}}}
	req, err := http.NewRequest(method, "http://upkeep-server"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set(server.LoginHeader, login)
	resp, err := c.Do(req)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("it didn't answer within %s. It may still be at a long list, and its log says what it takes", rereadWithin)
	} else if err != nil {
		return errors.Unwrap(err) // without the address that isn't one
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, 4<<20) // the names of a list of 1 MB
	if resp.StatusCode == http.StatusOK && is != nil {
		return json.NewDecoder(body).Decode(is)
	} else if resp.StatusCode == http.StatusOK {
		return nil
	}
	var said struct {
		Error string `json:"error"`
	}
	json.NewDecoder(body).Decode(&said)
	return errors.New(printable(cmp.Or(said.Error, resp.Status)))
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}
