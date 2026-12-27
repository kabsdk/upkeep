// Package setup is what root does with a machine's key and with its list of machines: the commands key and add, which
// upkeep-agent and upkeep-server both have, and the agent's register (decision 81). Nothing in it talks to another machine, and nothing that it prints is secret.
package setup

import (
	"bytes"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/keys"
	"github.com/kabsdk/upkeep/internal/machines"
)

// Lock is where Machine.Lock is, for both programs: /run is root's, and it is empty after a boot.
const Lock = "/run/upkeep-machines.lock"

// ServerConfig is where the Upkeep server's config is.
const ServerConfig = "/etc/upkeep/server.yaml"

// Machine is this machine, as one of the two programs sees it.
type Machine struct {
	Program string // upkeep-agent or upkeep-server
	Kind    keys.Kind
	Config  string // the file that has its name
	Other   string // the other program's. If it is there, the list is that one's too
	Files   agentconfig.Files
	// The files. The agent's key and the server's are both here on a machine that is both.
	AgentKey, ServerKey, List string
	// The user that the server runs as, whose its key is. The agent's is root's.
	ServerUser uint32
	// Lock is a file that only root can open. The command that has it locked works on the others.
	Lock string
	// Why the key cannot be another one now, or nil if it can, by what the program wrote down.
	InUse func() error
	// Whether the service runs.
	Runs func() (bool, error)
	// Reread has the running service read the list now, and comes back once it goes by it. nil if it reads the list only when it starts.
	Reread func() error
	// Knows is what the server knows, also while it does not run. nil for an agent.
	Knows func() (Known, error)
}

func (m Machine) knows() (Known, error) {
	if m.Knows == nil {
		return Known{}, nil
	}
	return m.Knows()
}

// Command does what the words after the program's name ask for: key, add, or an agent's register. It is false if they were wrong.
func (m Machine) Command(args []string, stdin io.Reader, stdout, stderr io.Writer) (code int, ok bool) {
	const another = "--new"
	var words []string
	replace := false
	for _, a := range args[1:] {
		if a == another && !replace {
			replace = true
			continue
		}
		words = append(words, a)
	}
	if !m.root(args, stderr) {
		return 2, true
	}
	switch {
	case args[0] == "register" && m.Kind == keys.Agent:
		// One line and no more, whatever is in quotes.
		if len(words) != 3 || words[0] != "--server" || strings.HasPrefix(words[1], "-") || len(strings.Fields(words[1]+" "+words[2])) != 2 {
			fmt.Fprintf(stderr, "%s: register takes %s. On the Upkeep server's machine, sudo upkeep-server key prints the whole command\n", m.Program, registers)
			return 2, true
		}
		return m.add([]string{string(keys.Server), words[1], words[2]}, replace, stdin, stdout, stderr), true
	case args[0] == "add" && !slices.ContainsFunc(words, func(w string) bool { return strings.HasPrefix(w, "-") }):
		return m.add(words, replace, stdin, stdout, stderr), true
	case args[0] == "key" && len(words) == 0:
		return m.newKey(replace, stdout, stderr), true
	case args[0] == "key" && len(args) == 2 && args[1] == "--pem" && m.Kind == keys.Server:
		return m.pem(stdout, stderr), true
	}
	return 0, false
}

// registers is what register takes.
const registers = "--server NAME HASH"

func (m Machine) keyFile() string {
	if m.Kind == keys.Server {
		return m.ServerKey
	}
	return m.AgentKey
}

// secret reads a file with a key, which only its owner may read.
func (m Machine) secret(kind keys.Kind) ([]byte, error) {
	files, path := m.Files, m.AgentKey
	if files.KeyOwner = nil; kind == keys.Server {
		files.KeyOwner, path = &m.ServerUser, m.ServerKey
	}
	return files.ReadKey(path)
}

func (m Machine) root(args []string, stderr io.Writer) bool {
	if uint32(os.Geteuid()) == m.Files.Owner {
		return true
	}
	// Without the rest: it may be what another machine printed, and this gets copied.
	command := args[0]
	if command == "register" {
		command += " " + registers
	}
	fmt.Fprintf(stderr, "%s: only root may do this: sudo %s %s\n", m.Program, m.Program, command)
	return false
}

// named is what a config says of the machine. A config that cannot be used otherwise says this too: the key comes first on a new machine,
// before the jobs' scripts are there.
type named struct {
	name    string
	server  string   // an agent's
	members []string // the others in its group
}

func (m Machine) named() (n named, err error) {
	data, err := m.Files.ReadFile(m.Config)
	if errors.Is(err, agentconfig.ErrNotExist) {
		return n, nil
	}
	field := "agent_name"
	if m.Kind == keys.Server {
		field = "name"
	}
	var root yaml.Node
	if err == nil && (yaml.Unmarshal(data, &root) != nil || len(root.Content) != 1) {
		err = errors.New("it cannot be read")
	}
	if err != nil {
		return n, fmt.Errorf("this machine's name comes from %s in %s, and %w. See %s check-config", field, m.Config, err, m.Program)
	}
	n.name = value(root.Content[0], field).Value
	if why := keys.NameProblem(n.name); n.name == "" {
		return n, fmt.Errorf("this machine's name comes from %s in %s, and there is none", field, m.Config)
	} else if why != "" {
		return n, fmt.Errorf("%s in %s: %s", field, m.Config, why)
	}
	n.server = value(value(root.Content[0], "upkeep_server"), "name").Value
	for _, o := range value(value(root.Content[0], "group"), "members").Content {
		if o.Value != n.name && keys.NameProblem(o.Value) == "" {
			n.members = append(n.members, o.Value)
		}
	}
	return n, nil
}

// value is that of a key in a mapping, or an empty one.
func value(n *yaml.Node, key string) *yaml.Node {
	for i := 0; n.Kind == yaml.MappingNode && i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i+1]
		}
	}
	return new(yaml.Node)
}

// lock keeps a second command from working on the same files. Whoever can open a file or a directory can lock it, so /etc/upkeep itself
// would not do.
func (m Machine) lock(stderr io.Writer) (unlock func(), err error) {
	if err := m.Files.CheckDir(filepath.Dir(m.List)); errors.Is(err, agentconfig.ErrNotExist) {
		return nil, fmt.Errorf("%w: make it, root's, mode 0755", err)
	} else if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(m.Lock, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		fmt.Fprintf(stderr, "%s: waiting for another key, register or add on this machine to end\n", m.Program)
		for err = syscall.EINTR; err == syscall.EINTR; {
			err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s cannot be locked: %w", m.Lock, err)
	}
	return func() { f.Close() }, nil
}

// key reads this machine's key. It is nil if there is none.
func (m Machine) key(name string) (*keys.Key, error) {
	k, _, err := m.readKey(name)
	return k, err
}

// errUnusable is a key's file that is there and is no use.
var errUnusable = errors.New("cannot be used")

// readKey also says what the file has, if it could be read.
func (m Machine) readKey(name string) (*keys.Key, []byte, error) {
	path := m.keyFile()
	data, err := m.secret(m.Kind)
	if errors.Is(err, agentconfig.ErrNotExist) {
		return nil, nil, nil
	}
	var k *keys.Key
	if err == nil {
		k, err = keys.Read(data, m.Kind, name)
	}
	other := (*keys.OtherMachineError)(nil)
	switch again := fmt.Sprintf("sudo %s key --new", m.Program); {
	case errors.As(err, &other):
		return nil, data, fmt.Errorf("%s: %w. If its name is %s now, it needs a key of its own: %s", path, err, name, again)
	case errors.Is(err, fs.ErrPermission):
		return nil, nil, fmt.Errorf("only root can read %s", path)
	case errors.Is(err, agentconfig.ErrExposed):
		return nil, data, fmt.Errorf("%s %w: %w. Put that right. If somebody else may have read it, make another one: %s", path, errUnusable, err, again)
	case err != nil:
		return nil, data, fmt.Errorf("%s %w: %w. Put it right, or put a copy of it back. If there is none, %s makes another, and whoever "+
			"has this machine's line needs the new one", path, errUnusable, err, again)
	}
	return k, data, nil
}

// keep writes this machine's key into its file.
func (m Machine) keep(k *keys.Key) error {
	data, err := k.File()
	if err != nil {
		return err
	}
	owner := -1 // whose this process is, which is root's
	if m.Kind == keys.Server {
		owner = int(m.ServerUser)
	}
	return durable.WriteFileFor(m.keyFile(), data, owner)
}

// newKey prints this machine's line for the lists of the others, which is all that comes on stdout, once it has made the key if there is
// none. With another, it makes another in any case. What to do with the line is on stderr.
func (m Machine) newKey(another bool, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintf(stderr, "%s: %v\n", m.Program, err)
		return 1
	}
	n, err := m.named()
	if err == nil && n.name == "" {
		err = fmt.Errorf("there is no %s yet, and this machine's name comes from there: write it first", m.Config)
	}
	if err != nil {
		fail(err)
		return 2
	}
	unlock, err := m.lock(stderr)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	k, err := m.key(n.name)
	had := k != nil || err != nil
	if err != nil && !another {
		return fail(err)
	}
	old := ""
	if id := m.Identity(n.name); id.keyLost && !another {
		return fail(id.KeyWhy)
	} else if id.keyLost {
		old = n.name // who knows this server knows it by that one
	}
	if had && another {
		runs, unsure := m.Runs() // first, so that nothing starts after the look at what is in use
		err := m.InUse()
		if stop := "sudo systemctl stop " + service(m.Kind); err != nil {
		} else if m.Kind == keys.Agent && unsure != nil {
			err = fmt.Errorf("whether the agent runs cannot be told: %w. Stop it first: %s", unsure, stop)
		} else if m.Kind == keys.Agent && runs {
			err = errors.New("the agent runs, and could get its group's lease with the old key. Stop it first: " + stop)
		}
		if err != nil {
			return fail(fmt.Errorf("the key stays as it is: %w", err))
		}
		old = n.name // or nobody knows whose it was
		if data, err := m.secret(m.Kind); err == nil && keys.Made(data, m.Kind) != "" {
			old = keys.Made(data, m.Kind)
		}
	}
	if !had || another {
		if k, err = keys.New(m.Kind, n.name); err == nil {
			err = m.keep(k)
		}
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(stderr, "%s is made, for %s.\n", m.keyFile(), n.name)
	}
	fmt.Fprintln(stdout, k.Line())
	m.next(n, k, old, !had || another, nil, stderr)
	return 0
}

// pem prints the server's two certificates, which are the file that a program of others trusts the server by.
func (m Machine) pem(stdout, stderr io.Writer) int {
	n, err := m.named()
	var k *keys.Key
	if err == nil {
		k, err = m.key(n.name)
	}
	if err == nil && k == nil {
		err = fmt.Errorf("there is no key yet: sudo %s key", m.Program)
	}
	var out bytes.Buffer
	if err == nil {
		for _, certificate := range []func() (tls.Certificate, error){k.Certificate, k.OtherCertificate} {
			c, cerr := certificate()
			if err = cerr; err != nil {
				break
			}
			pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]})
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", m.Program, err)
		return 1
	}
	stdout.Write(out.Bytes())
	return 0
}

// add puts lines into the list, which are args or else on stdin. On an agent's machine it makes the key too, and says what comes next.
func (m Machine) add(args []string, replace bool, stdin io.Reader, stdout, stderr io.Writer) (code int) {
	fail := func(err error) int {
		for _, l := range strings.Split(err.Error(), "\n") {
			fmt.Fprintf(stderr, "%s: %s\n", m.Program, l)
		}
		return 1
	}
	lines, err := m.lines(args, stdin, stderr)
	if err != nil {
		fail(err)
		fmt.Fprintln(stderr, "Nothing is added.")
		return 1
	}
	unlock, err := m.lock(stderr)
	if err != nil {
		return fail(err)
	}
	defer unlock()
	n, err := m.named()
	unread := err != nil
	var k *keys.Key
	if err == nil && n.name != "" {
		k, err = m.key(n.name)
	}
	// Whatever is wrong with this machine, another can be put out.
	broken := err != nil && !slices.ContainsFunc(lines, func(l machines.Machine) bool { return l.Key != nil })
	if broken {
		n = named{}
	} else if err != nil {
		if code = fail(err); unread {
			code = 2
		}
		return code
	}
	own, made := m.own(), m.Kind == keys.Agent && k == nil && n.name != ""
	if made {
		if k, err = keys.New(m.Kind, n.name); err != nil {
			return fail(err)
		}
		own = append(own, machines.Own{Kind: k.Kind, Name: k.Name, Key: k.Hash(), New: true})
	}
	data, err := m.Files.ReadFile(m.List)
	if err != nil && !errors.Is(err, agentconfig.ErrNotExist) {
		return fail(err)
	}
	if len(data) > machines.MaxSize {
		return fail(fmt.Errorf("%s is longer than %d MB", m.List, machines.MaxSize>>20))
	}
	both := slices.ContainsFunc(own, func(o machines.Own) bool { return o.Kind != m.Kind })
	if _, err := m.Files.FS.Lstat(m.Other); err == nil {
		both = true
	}
	out, done, err := machines.Add(data, lines, machines.Here{Own: own, Both: both}, replace)
	if no := (*machines.RefusedError)(nil); errors.As(err, &no) {
		fail(err)
		fmt.Fprintln(stderr, "Nothing is added.")
		if no.New && len(args) > 0 {
			var said []string
			for _, l := range lines { // and not args: this gets copied
				said = append(said, l.String())
			}
			fmt.Fprintf(stderr, "If that is meant: %s\n", adding(m.Kind, true, said...))
		} else if no.New {
			fmt.Fprintf(stderr, "If that is meant, give the same lines to %s\n", adding(m.Kind, true))
		}
		return 1
	}
	if err != nil {
		return fail(err)
	}
	// The file may have lost lines that the server goes by, or did when it could last use it. With only the new ones it would put all the others out.
	after := machines.Read(out)
	known, err := m.knows()
	if err != nil && machines.Read(data).Empty() && !replace {
		fail(fmt.Errorf("%s has no line that counts, and this cannot tell whether the Upkeep server had agents before: %w. If it had, put the file back first. "+
			"If it had none, give the same lines to sudo %s add --new", m.List, err, m.Program))
		fmt.Fprintln(stderr, "Nothing is added.")
		return 1
	}
	lost, now := slices.DeleteFunc(known.Agents, func(name string) bool {
		o, ok := after.Agents[name]
		return ok && o.Key != nil || slices.ContainsFunc(lines, func(l machines.Machine) bool { return l.Kind == keys.Agent && l.Name == name })
	}), known.Now
	if len(lost) > 0 && machines.Read(data).Empty() && !replace {
		why := fmt.Sprintf("the last list that the Upkeep server could use had a key for %s. With only the new lines they could not connect", some(lost))
		if now {
			why = "the Upkeep server goes on with the list that it had. With only the new lines it would put out " + some(lost)
		}
		fail(fmt.Errorf("%s has no line that counts, and %s. "+
			"Put the file back first, or add the lines of all agents at once: sudo upkeep-agent key prints each on its machine", m.List, why))
		fmt.Fprintln(stderr, "Nothing is added.")
		return 1
	}
	if made {
		if err := m.keep(k); err != nil {
			return fail(err)
		}
	}
	changed := slices.ContainsFunc(done, func(c machines.Change) bool { return !c.Same })
	if changed {
		if err := durable.WriteReadable(m.List, out); err != nil {
			return fail(err)
		}
	}
	var others []string // agents whose lines change nothing here
	if m.Kind == keys.Agent && n.name != "" && !both {
		for _, c := range done {
			if c.Kind == keys.Agent && c.Name != n.name && !slices.Contains(n.members, c.Name) {
				others = append(others, c.Name)
			}
		}
	}
	for _, c := range done {
		if len(others) > 1 && c.Kind == keys.Agent && slices.Contains(others, c.Name) {
			continue
		}
		s := became(c)
		if n.name != "" && !both {
			s += m.elsewhere(n, c)
		}
		fmt.Fprintln(stdout, s)
		if len(c.Also) > 0 {
			fmt.Fprintf(stdout, "Whoever has %s is believed as %s too, as with a spare key. If that may be somebody else, this leaves only the line above:\n  %s\n",
				strings.Join(c.Also, " or "), c.Name, adding(m.Kind, true, c.String()))
		}
	}
	if len(others) > 1 {
		fmt.Fprintf(stdout, "The list has the lines of %s too. They are not in this machine's group, so here those change nothing.\n", some(others))
	}
	if m.Reread != nil {
		m.reread(lost, now, stdout)
	}
	// An agent that runs goes on with what it had, but for what it does not use.
	here := changed
	if m.Kind == keys.Agent && n.server != "" {
		here = uses(machines.Read(data), n.server, n.members) != uses(after, n.server, n.members)
	}
	told := k != nil && slices.ContainsFunc(lines, func(l machines.Machine) bool { return l.Name == n.name && l.Key != nil && *l.Key == k.Hash() })
	switch {
	case broken: // which is not what this was about
	case m.Kind == keys.Agent && (changed || made || n.name == "" || m.wrong(n)):
		among := func(kind keys.Kind, name string) bool {
			return !told && slices.ContainsFunc(done, func(c machines.Change) bool {
				return !c.Same && !c.Alone && c.Key != nil && c.Kind == kind && c.Name == name
			})
		}
		if made && !told {
			among = nil
		}
		m.next(n, k, "", here || made, among, stdout)
	case m.Kind == keys.Agent:
		if !told {
			fmt.Fprintln(stdout, "Nothing is missing here. The others need the line that sudo upkeep-agent key prints.")
		}
		m.start(false, stdout)
	case n.name != "":
		m.warn(n, false, lines, stdout)
		if k != nil {
			m.start(false, stdout)
		}
	}
	return 0
}

// reread has the running server go by the list, or says when it will.
func (m Machine) reread(lost []string, now bool, w io.Writer) {
	if len(lost) > 0 && !now {
		fmt.Fprintf(w, "The last list that the Upkeep server could use had a key for %s too. The file has none, so they cannot connect.\n", some(lost))
	}
	if runs, err := m.Runs(); err == nil && !runs {
		return
	}
	if err := m.Reread(); err != nil {
		fmt.Fprintf(w, "The Upkeep server has not taken the list yet, and looks at it every 30 seconds: %v\n", err)
		return
	}
	said := "The Upkeep server goes by the list now."
	if len(lost) > 0 && now {
		said += " It had more, and has put out " + some(lost) + ": the file has no key for them."
	}
	fmt.Fprintln(w, said)
}

// became says what became of one line that was to be added. A machine can have two, as an agent and as the server.
func became(c machines.Change) string {
	who := fmt.Sprintf("%s %s", c.Kind, c.Name)
	switch {
	case c.Same:
		return who + " is there already."
	case c.Key == nil:
		who += " is here without a key: nobody with its name is believed."
	case c.Alone && c.Kind == keys.Agent: // none of its lines counted
		who += " has only this line now, so it counts again."
	case c.Alone:
		who += " has only this line now."
	case len(c.Was) > 0:
		return fmt.Sprintf("%s has its new key, in place of %s.", who, some(c.Was))
	default:
		return who + " is added."
	}
	if len(c.Was) > 0 {
		who += fmt.Sprintf(" Taken out: %s.", some(c.Was))
	}
	return who
}

// elsewhere says that a line is for others. All machines may get the same lines, so that is not wrong. But whoever is on the wrong machine
// sees it so.
func (m Machine) elsewhere(n named, c machines.Change) string {
	switch {
	case c.Kind == m.Kind && c.Name == n.name:
		return " That is this machine: the others need this line, and here it changes nothing."
	case m.Kind == keys.Server && c.Kind == keys.Server:
		return " That is an Upkeep server: the agents need this line, and here it changes nothing."
	case m.Kind == keys.Agent && c.Kind == keys.Agent && !slices.Contains(n.members, c.Name):
		return " It is not in this machine's group, so here its line changes nothing."
	}
	return ""
}

// next says what comes after key and after add: what the others need of this machine, what it needs of them, and how it starts with that.
// old is whose key it was that k took the place of, if it did. Who is not among those whose line is new here has had this machine's line for as
// long; without among, nobody has it.
func (m Machine) next(n named, k *keys.Key, old string, changed bool, among func(kind keys.Kind, name string) bool, w io.Writer) {
	if n.name == "" {
		fmt.Fprintf(w, "There is no %s yet. Write it, and then run this command again: it makes this machine's key, and says what comes next.\n", m.Config)
		return
	}
	list := machines.Read(nil)
	if data, err := m.Files.ReadFile(m.List); err == nil {
		list = machines.Read(data)
	}
	replaces := old == n.name
	if m.Kind == keys.Server {
		if changed {
			fmt.Fprintln(w, "Keep a copy of the key's file where your passwords are: without it, every agent needs a new line.")
		}
		fmt.Fprintf(w, "Each agent needs this line. On its machine:\n  %s\n", adding(keys.Agent, replaces, k.Line()))
		if !changed { // it may be a spare one that somebody put there
			fmt.Fprintln(w, "If somebody else may have another key of this Upkeep server, write register --new: without that, an agent that has the other key's line goes on believing it.")
		}
	} else {
		servers, members := []string{n.server}, n.members
		for _, o := range list.Servers {
			if !slices.Contains(servers, o.Name) {
				servers = append(servers, o.Name)
			}
		}
		if n.server == "" {
			servers = []string{"the Upkeep server's machine"}
		}
		on := "The others need this machine's line. On"
		if among != nil {
			servers = slices.DeleteFunc(servers, func(name string) bool { return !among(keys.Server, name) })
			members = slices.DeleteFunc(slices.Clone(members), func(name string) bool { return !among(keys.Agent, name) })
			on = "If this machine's line is not there yet, on"
		}
		if len(servers) > 0 {
			fmt.Fprintf(w, "%s %s:\n  %s\n", on, some(servers), adding(keys.Server, replaces, k.Line()))
			on = "On"
		}
		if len(members) > 0 {
			fmt.Fprintf(w, "%s %s:\n  %s\n", on, and(members), adding(keys.Agent, replaces, k.Line()))
		}
		if among == nil && slices.ContainsFunc(members, func(o string) bool { return list.Agents[o].Key == nil }) {
			fmt.Fprintln(w, "Or collect the lines of all of them first: both commands take any number at once, from standard input, and the same ones can go to every machine.")
		}
	}
	if old != "" && old != n.name {
		fmt.Fprintf(w, "The key that was here before was made for %s. If there is still such a machine, its line stays as it is on the others. If this is that "+
			"machine under another name, take that line out there.\n", old)
	}
	m.warn(n, changed && old != "", nil, w)
	if m.Kind == keys.Server || len(of(list.Servers, n.server)) > 0 { // else add says it, once the server's line is there
		m.start(changed, w)
	}
}

// adding is what root types to put lines into the list of a machine of that kind. An agent registers with a server, and adds the members of
// its group. With another, a line may take the place of the one that is there.
func adding(on keys.Kind, another bool, lines ...string) string {
	verb := "add"
	if server, ok := strings.CutPrefix(strings.Join(lines, " "), string(keys.Server)+" "); ok && on == keys.Agent && len(lines) == 1 {
		verb, lines = "register", []string{"--server " + server}
	}
	if another {
		verb += " --new"
	}
	return strings.Join(append([]string{"sudo", service(on), verb}, lines...), " ")
}

// start says how the program starts with what is new, or at all.
func (m Machine) start(changed bool, w io.Writer) {
	runs, _ := m.Runs()
	if changed && runs {
		fmt.Fprintf(w, "Then here, as it goes on with what it had until then:\n  sudo %s check-config && sudo systemctl restart %s\n", m.Program, service(m.Kind))
	} else if !runs {
		fmt.Fprintf(w, "Then here:\n  sudo %s check-config && sudo systemctl enable --now %s\n", m.Program, service(m.Kind))
	}
}

func (m Machine) warn(n named, replaced bool, lines []machines.Machine, w io.Writer) {
	warnings, problems := m.check(n, replaced, lines)
	for _, p := range slices.Concat(problems, warnings) {
		fmt.Fprintf(w, "warning: %s\n", p)
	}
}

func (m Machine) wrong(n named) bool {
	warnings, problems := m.check(n, false, nil)
	return len(warnings)+len(problems) > 0
}

func (m Machine) lines(args []string, stdin io.Reader, stderr io.Writer) ([]machines.Machine, error) {
	if len(args) > 0 {
		return machines.ParseLines(args)
	}
	if f, ok := stdin.(*os.File); ok {
		if _, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS); err == nil {
			fmt.Fprintln(stderr, "Paste the lines here, each as sudo upkeep-agent key or sudo upkeep-server key prints it on its machine, and end with Ctrl+D on a new line:")
		}
	}
	data, err := io.ReadAll(io.LimitReader(stdin, machines.MaxSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > machines.MaxSize {
		return nil, fmt.Errorf("that is more than %d MB", machines.MaxSize>>20)
	}
	return machines.ParseText(string(data))
}

// own are the keys that are on this machine. One that cannot be read is none: whoever needs it says so.
func (m Machine) own() []machines.Own {
	var all []machines.Own
	for _, kind := range []keys.Kind{keys.Agent, keys.Server} {
		data, err := m.secret(kind)
		if err != nil {
			continue
		}
		if k, err := keys.Read(data, kind, keys.Made(data, kind)); err == nil {
			all = append(all, machines.Own{Kind: k.Kind, Name: k.Name, Key: k.Hash()})
		}
	}
	return all
}

// service is the program that uses the key, and its unit.
func service(k keys.Kind) string {
	if k == keys.Server {
		return "upkeep-server"
	}
	return "upkeep-agent"
}

func and(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last]
}
