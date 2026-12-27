package main

import (
	"bytes"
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
	m.Reread = func() error { return askServer(a.uid, http.MethodPost, server.ListPath, &struct{}{}) }
	m.Knows = func() (is setup.Known, err error) {
		if err = askServer(a.uid, http.MethodGet, server.KnowsPath, &is); err != nil { // it does not run, or is starting, or cannot
			why := err
			if is, err = lastKnown(); err != nil {
				err = fmt.Errorf("%w. The Upkeep server cannot be asked either: %w", err, why)
			}
		}
		for i := range is.Agents {
			is.Agents[i] = printable(is.Agents[i])
		}
		for i, o := range is.Out {
			is.Out[i].Agent, is.Out[i].Of = printable(o.Agent), printable(o.Of)
		}
		return is, err
	}
	return m, nil
}

const rereadWithin = 30 * time.Second

var errSilent = errors.New("it does not answer. See systemctl status upkeep-server: it may be starting, or cannot start")

// lastKnown is what the server's database has of the keys.
func lastKnown() (is setup.Known, err error) {
	as, err := dataOwner()
	if errors.Is(err, fs.ErrNotExist) {
		return is, nil
	} else if err != nil {
		return is, err
	}
	var out, errs short
	if _, err := as.do(lastKeys, "-", nil, &out, &errs); err != nil {
		return is, errors.New(cmp.Or(strings.TrimSpace(errs.said.String()), err.Error()))
	}
	return is, json.Unmarshal(out.said.Bytes(), &is)
}

// mostSaid is more than the server knows of the keys of 10,000 agents.
const mostSaid = 16 << 20

// short keeps what that user's process says.
type short struct{ said bytes.Buffer }

func (s *short) Write(p []byte) (int, error) {
	if s.said.Len()+len(p) > mostSaid {
		return 0, errors.New("it says too much")
	}
	return s.said.Write(p)
}

// askServer asks the server that runs on this machine, as the user uid, something on the socket that it has for root. The answer goes to is.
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
		return fmt.Errorf("it did not answer within %s. It may still be at a long list, and its log says what it takes", rereadWithin)
	} else if err != nil {
		return errors.Unwrap(err) // without the address that is not one
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, mostSaid)
	if resp.StatusCode == http.StatusOK {
		return json.NewDecoder(body).Decode(is)
	}
	var said struct {
		Error string `json:"error"`
	}
	json.NewDecoder(body).Decode(&said)
	return errors.New(printable(cmp.Or(said.Error, resp.Status)))
}

// printable is what that user's program says, as root's terminal may have it.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, s)
}
