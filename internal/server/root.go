package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"path/filepath"
	"syscall"

	"github.com/kabsdk/upkeep/internal/local"
)

// Root on the server's machine asks on a local socket, with upkeepctl and without a token (decision 79). The kernel says who is at the
// other end. There is the API and not the page.

// Socket is where root asks. The unit makes its directory, which has nothing else in it: the one with the metrics is there for others.
const Socket = "/run/upkeep-server-root/server.sock"

// LoginHeader is the name of who logged in and became root, as upkeepctl found it. The server cannot look itself: its unit hides the
// processes of others from it. Only root is heard here, who could log in as anybody.
const LoginHeader = "Upkeep-Login"

const (
	rootsSocket = "root's socket"            // what the log calls it
	onServer    = " on the server's machine" // after how an agent names its own root, so that nobody takes the one for the other
)

// ListenRoot makes the socket. The server's lock says that no other server uses an old one.
func ListenRoot(path string) (*net.UnixListener, error) {
	l, err := local.Listen(path, 0o600, -1)
	if errors.Is(err, fs.ErrNotExist) { // the server's own unit makes it: this is another, such as a copy of an older one
		return nil, fmt.Errorf("there is no directory %s, which the Upkeep server's unit makes with RuntimeDirectory=upkeep-server upkeep-server-root. "+
			"This says which unit it runs with: systemctl cat upkeep-server", filepath.Dir(path))
	}
	return l, err
}

type rootKey struct{}

// fromRoot says whether a request came on root's socket.
func fromRoot(r *http.Request) bool { return r.Context().Value(rootKey{}) != nil }

// rootsCaller is root, who may do anything there.
func rootsCaller(r *http.Request) caller {
	return caller{name: local.AsRoot(r.Header.Get(LoginHeader)) + onServer, role: "admin", root: true}
}

// ServeRoot answers root on l until ctx ends, and removes the socket.
func (s *Server) ServeRoot(ctx context.Context, l *net.UnixListener) error {
	mux := http.NewServeMux()
	s.handleAPI(mux)
	mux.HandleFunc("POST "+ListPath, s.allow("admin", s.apiReadList))
	mux.HandleFunc("GET "+KnowsPath, s.allow("admin", s.apiKnows))
	hs := s.httpServer(context.WithValue(ctx, rootKey{}, true), mux, rootsSocket)
	next := hs.Handler
	hs.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = rootsSocket // a local socket has no address
		if login := r.Header[LoginHeader]; len(login) != 1 || !local.Shown(login[0]) {
			fail(w, http.StatusBadRequest, "say who logged in and is root, for the record, in the header "+LoginHeader+": their name, or nothing if nobody did")
			return
		}
		next.ServeHTTP(w, r)
	})
	return unlessClosed(hs.Serve(rootOnly{l, s, local.Peer}))
}

// rootOnly is a listener that has only root's connections.
type rootOnly struct {
	*net.UnixListener
	s    *Server
	peer func(*net.UnixConn) (*syscall.Ucred, error)
}

func (l rootOnly) Accept() (net.Conn, error) {
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		cred, err := l.peer(conn)
		if err == nil && cred.Uid == l.s.root {
			return conn, nil
		}
		conn.Close()
		if !l.s.strangerSays() {
			continue
		}
		if err != nil {
			l.s.log.Warn(rootsSocket+" refused a connection: cannot tell whose it is", "error", err)
		} else {
			l.s.log.Warn(rootsSocket+" refused a connection: only root may ask there", "uid", cred.Uid)
		}
	}
}
