package setup

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/keys"
)

// Who a machine is and whom it believes, and why it cannot talk to the server or to its group: the words that upkeep-agent status has.
func TestIdentity(t *testing.T) {
	const its, second = "server " + server + " " + one + "\n", "agent " + app02 + " " + two + "\n"
	others := []string{app02, app03}
	for _, c := range []struct {
		name, list         string // - for no list, and OWN for this machine's line
		nokey              bool
		does               func(m *machine)
		key, server, group string // why there is none, or it cannot be asked
		servers            int
		agents             string // whose keys it knows
	}{
		{"nothing yet", "-", true, nil, "there is no /agent.key: sudo upkeep-agent key makes it", "/machines has no line that counts for the Upkeep server, " + server, "no line that counts for " + app02 + " and " + app03, 0, ""},
		{"alone with its server", its, false, nil, "", "", "no line that counts for " + app02 + " and " + app03 + ", from this machine's group. On each machine, sudo upkeep-agent key prints its line. Until then nobody", 1, app01},
		{"all of them", its + second + "agent " + app03 + " " + three, false, nil, "", "", "", 1, app01 + " " + app02 + " " + app03},
		{"one is out", its + second + "agent " + app03 + " none", false, nil, "", "", "no key (none) for " + app03 + ", from this machine's group. Until then nobody", 1, app01 + " " + app02},
		{"one is out and one is missing", its + "agent " + app03 + " none", false, nil, "", "", app02, 1, app01},
		{"a server with two keys", its + "server " + server + " " + three + "\nserver upkeep02.example.com " + three + "\n" + second, false, nil, "", "", app03, 2, app01 + " " + app02},
		{"its own line has another key", its + "agent " + app01 + " " + three, false, nil, "", "", app02, 1, app01},
		{"a list that others can write", its + second, false, func(m *machine) { os.Chmod(m.List, 0o666) }, "", "/machines is writable by its group and others", "/machines is writable by its group and others", 0, app01},
		{"a key that others can read", its, false, func(m *machine) { os.Chmod(m.AgentKey, 0o644) }, "/agent.key cannot be used", "", app02, 1, ""},
	} {
		m := newMachine(t, keys.Agent, grouped)
		if !c.nokey {
			m.do("", "key")
		}
		if c.list != "-" {
			m.write(m.List, c.list, 0o644)
		}
		if c.does != nil {
			c.does(m)
		}
		id := m.Identity(app01)
		why, group := "", strings.Join(id.NoMembers(others), "; ")
		if id.KeyWhy != nil {
			why = id.KeyWhy.Error()
		}
		for i, x := range [][2]string{{why, c.key}, {id.NoServer(server), c.server}, {group, c.group}} {
			if got := strings.ReplaceAll(x[0], m.dir(), ""); (got == "") != (x[1] == "") || !strings.Contains(got, x[1]) {
				t.Errorf("%s, %d: %q, want %q", c.name, i, got, x[1])
			}
		}
		if (id.Key == nil) != (c.key != "") || len(id.Servers(server)) != c.servers || len(id.NoMembers(nil)) != 0 {
			t.Errorf("%s: the key %v, the servers %v", c.name, id.Key != nil, id.Servers(server))
		}
		known := id.Agents()
		for _, o := range []string{app01, app02, app03} {
			if _, ok := known[o]; ok != strings.Contains(c.agents, o) {
				t.Errorf("%s: it knows %v", c.name, known)
			}
		}
		if id.Key != nil && known[app01] != id.Key.Hash() {
			t.Errorf("%s: it takes another key than its own for its own", c.name)
		}
		if string(id.ListData) != m.read(m.List) && id.ListWhy == nil || (c.list == "-") != errors.Is(id.ListWhy, agentconfig.ErrNotExist) || !strings.HasPrefix(m.read(m.AgentKey), string(id.KeyData)) {
			t.Errorf("%s: what the files have", c.name)
		}
	}
}

// The two programs look at the same files, each for its own.
func TestPrograms(t *testing.T) {
	a, s := Agent(), Server("/etc/upkeep/server.yaml", 4711)
	if a.Config != "/etc/upkeep/agent.yaml" || a.Other != s.Config || s.Other != a.Config || a.List != s.List || a.AgentKey != s.AgentKey || a.ServerKey != s.ServerKey || a.Lock != s.Lock ||
		a.keyFile() != "/etc/upkeep/agent.key" || s.keyFile() != "/etc/upkeep/server.key" || s.ServerUser != 4711 || a.Program != "upkeep-agent" || s.Program != "upkeep-server" || s.InUse() != nil {
		t.Errorf("%+v\n%+v", a, s)
	}
}
