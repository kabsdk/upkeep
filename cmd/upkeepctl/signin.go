package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// signIn asks for a code that the page gave, and keeps what the server gives for it in ~/.config/upkeep/session: from then on
// upkeepctl is the person who is signed in to the page, until that ends.
func signIn(stdin io.Reader, stdout, stderr io.Writer) int {
	failed := func(err error) int {
		fmt.Fprintln(stderr, "upkeepctl sign-in:", err)
		return 1
	}
	at, _, err := theServer()
	if err == nil && at.base == "" {
		if err = noServer(isSocket(socket)); isRoot() && isSocket(socket) {
			err = errors.New("root needs no sign-in for the Upkeep server on this machine: sudo upkeepctl agents. To sign in to another one, " + nameServer)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "upkeepctl:", err)
		return 2
	}
	c := connect(at)
	file := home("session")
	if file == "" {
		return failed(errors.New("you have no home directory to keep the sign-in in"))
	}
	page, err := c.page()
	if err != nil {
		return failed(err)
	}
	// From stdin, and not as an argument, which others on this machine could read and the shell would keep.
	fmt.Fprintf(stderr, "On %s choose Command line, and type the code that it shows: ", page)
	code, err := bufio.NewReader(io.LimitReader(stdin, 1<<10)).ReadString('\n')
	if code = strings.TrimSpace(code); code == "" {
		fmt.Fprintln(stderr)
		return failed(errors.Join(errors.New("no code"), notEOF(err)))
	}
	body, _ := json.Marshal(map[string]string{"code": code})
	resp, err := c.do(http.MethodPost, "/api/v1/sign-in", bytes.NewReader(body))
	if err != nil {
		return failed(err)
	}
	defer resp.Body.Close()
	var who struct {
		Token, Name, Role string
		Until             int64
	}
	if err := decode(resp.Body, &who); err != nil {
		return failed(err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return failed(err)
	}
	if err := keep(file, session{at.String(), who.Token}); err != nil {
		return failed(err)
	}
	fmt.Fprintf(stdout, "Signed in as %s, %s, until %s or until you sign out of the web interface.\n", who.Name, who.Role, time.UnixMilli(who.Until).Local().Format("2006-01-02 15:04"))
	// Whose name the log then has must be no surprise.
	if t := os.Getenv("UPKEEP_TOKEN_FILE"); t != "" {
		fmt.Fprintf(stdout, "But UPKEEP_TOKEN_FILE is set here, so upkeepctl uses the API token in %s until you unset it.\n", t)
	} else if usual, _ := usualServer(); usual == at && isThere(home("token")) {
		fmt.Fprintf(stdout, "Until upkeepctl sign-out it uses this, and not the API token in %s. A script that needs that one sets UPKEEP_TOKEN_FILE.\n", home("token"))
	}
	return 0
}

// page is where people open the page, which can be behind a proxy with a name of its own (people.sign_in.url): the server sends
// a browser there that signs in at another one. An error is one that the code would meet too.
func (c *client) page() (string, error) {
	once := *c.http
	once.Timeout = 5 * time.Second // the server may be waiting for the sign-in provider
	resp, err := once.Get(c.base + "/sign-in")
	if late := net.Error(nil); errors.As(err, &late) && late.Timeout() {
		return c.base, nil
	} else if err != nil {
		return "", c.noAnswer(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", errors.New("nobody can sign in to this Upkeep server: its server.yaml has no people.sign_in. Use an API token")
	}
	if to, err := resp.Location(); err == nil && to.Scheme == "https" && to.Path == "/sign-in" && to.Query().Has("moved") && hostName.MatchString(to.Host) {
		return "https://" + to.Host, nil
	}
	return c.base, nil
}

func isThere(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

var hostName = regexp.MustCompile(`^[A-Za-z0-9.:\[\]-]+$`)

func notEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// session is a sign-in as upkeepctl keeps it. It names its server, so that no other one is ever sent it.
type session struct {
	Server string `json:"server"` // as in ~/.config/upkeep/server
	Token  string `json:"token"`
}

func readSession(file string) (s session, err error) {
	data, err := readOwn(file)
	if err == nil && (json.Unmarshal(data, &s) != nil || s.Server == "" || s.Token == "") {
		err = fmt.Errorf("%s is not what upkeepctl sign-in wrote: remove it, and sign in again", file)
	}
	return s, err
}

// keep writes a file that only its owner can read, as a whole.
func keep(file string, s session) error {
	text, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(file), ".session-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(text, '\n'))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
}

// signOut ends the sign-in on the server, and forgets it here also when the server cannot be asked.
func signOut(stdout, stderr io.Writer) int {
	file := home("session")
	if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(stdout, "You are not signed in.")
		return 0
	}
	s, err := readSession(file)
	var at address
	if left, _ := ownCA(); err == nil && left != "" && !strings.Contains(s.Server, " ") {
		err = errors.New(left + ", and upkeepctl does not go by it any more")
	} else if err == nil {
		at, err = readAddress(file, s.Server)
	}
	if err == nil {
		c := connect(at)
		c.mine, c.token = true, s.Token
		var resp *http.Response
		if resp, err = c.do(http.MethodPost, "/api/v1/sign-out", nil); err == nil {
			resp.Body.Close()
		}
	}
	if rm := os.Remove(file); rm != nil {
		fmt.Fprintln(stderr, "upkeepctl sign-out:", rm)
		return 1
	}
	if err != nil && !errors.Is(err, errEnded) {
		fmt.Fprintf(stderr, "upkeepctl sign-out: forgotten here, but the Upkeep server could not be told, so it stays good there until it ends or you sign out of the web interface: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "Signed out.")
	return 0
}
