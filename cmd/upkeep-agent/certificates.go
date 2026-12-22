package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kabsdk/upkeep/internal/agent"
	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/identity"
)

// renewBefore is how long before a certificate expires the machine asks for the next one. Then there are 30 days to notice
// that nobody has signed it, before check-config warns, and 30 more until it has expired.
const renewBefore = 60 * 24 * time.Hour

// request is what a machine wants signed, for whoever has the CA's key.
type request struct {
	Use string `json:"use"`  // connection or lease
	To  string `json:"file"` // where the certificate goes
	Why string `json:"why"`
	CSR string `json:"csr,omitempty"` // none when it only says what it would ask for
}

// certificates says how it is with the CA, the list of what the CA has revoked, and the machine's two certificates. With
// ask, it says instead, as JSON, what the CA has to sign, once it has made the keys that aren't there. They never leave
// the machine. With dryRun too, it makes nothing, and says only what it would ask for.
func certificates(path string, files agentconfig.Files, ask, dryRun bool, stdout, stderr io.Writer) int {
	// The agent wouldn't start with it, and a certificate asked for by it may be for the wrong file or the wrong key.
	r := agentconfig.CheckFile(path, files)
	if !usable(path, r, "nothing is asked for", stderr) {
		return 2
	}
	c, id, now := r.Config, r.Config.Identity(files), time.Now()
	if files.Now != nil {
		now = files.Now()
	}
	day := func(t time.Time) string { return t.Local().Format(time.DateOnly) }
	code, all := 0, []request{}
	say := func(good bool, format string, a ...any) {
		w := stdout
		if !good {
			w, code = stderr, 1
		}
		fmt.Fprintf(w, format+"\n", a...)
	}
	switch {
	case ask: // without a CA, as on a new machine, it asks for both: the CA comes with them
	case id.CA == nil:
		say(false, "%s, the CA: %v", c.TLS.CA, id.CAWhy)
	case now.After(id.CA.Until()):
		say(false, "%s, the CA: it expired on %s, and this machine's clock says %s", c.TLS.CA, day(id.CA.Until()), day(now))
	default:
		say(true, "%s, the CA: good until %s", c.TLS.CA, day(id.CA.Until()))
	}
	switch {
	case ask:
	case id.CRLWhy != nil:
		say(false, "%s, what the CA has revoked: %v; until it can be used, the agent takes no lease messages", c.TLS.CRL, id.CRLWhy)
	case id.CA.Revoked() == 1:
		say(true, "%s, what the CA has revoked: 1 certificate", c.TLS.CRL)
	default:
		say(true, "%s, what the CA has revoked: %d certificates", c.TLS.CRL, id.CA.Revoked())
	}
	if !ask && id.CRLWhy == nil {
		for _, name := range id.CA.WithoutCRL() {
			say(false, "%s: it has no CRL of %s, which is in %s; until it has, the agent takes no server and no lease message with a "+
				"certificate of that CA. Put that CA's crl.pem in it too, below what is there", c.TLS.CRL, name, c.TLS.CA)
		}
	}
	for _, x := range []struct {
		name string
		agentconfig.Credential
	}{{"connection", id.Connection}, {"lease", id.Lease}} {
		why := ""
		switch {
		case errors.As(x.Why, new(*identity.RevokedError)):
			// Whoever revoked it doesn't want this machine to have another one before it has been rebuilt.
			say(false, "%s: %v. Rebuild the machine: then it gets new keys and certificates", x.File, x.Why)
			continue
		case errors.Is(x.Why, agentconfig.ErrSharedKey):
			say(false, "%s, for %s: %v. Delete %s, and run upkeep-agent certificates --requests: it makes another", x.File, x.Use,
				x.Why, x.KeyFile)
			continue
		case x.Key != nil && x.Cert != nil && x.Key.PublicKey.Equal(x.Cert.PublicKey) && !slices.Contains(x.Cert.DNSNames, c.AgentName):
			// A copy of another machine, or one that was renamed: whoever has the key speaks for the other name too.
			say(false, "%s, for %s: it is for %q, and this machine is %q in agent_name. So its key is that machine's, as in a copy of it. "+
				"If agent_name is right, delete %s, and run upkeep-agent certificates --requests: it makes another", x.File, x.Use,
				strings.Join(x.Cert.DNSNames, ", "), c.AgentName, x.KeyFile)
			continue
		case x.Why != nil:
			why = x.Why.Error()
		case x.Cert.NotAfter.Before(now.Add(renewBefore)):
			why = "it expires on " + day(x.Cert.NotAfter)
		}
		if !ask {
			switch {
			case x.Why != nil:
				say(false, "%s, for %s: %s", x.File, x.Use, why)
			case x.Cert.NotAfter.Before(now.Add(agentconfig.WarnBefore)):
				say(true, "%s, for %s: good until %s, which is within 30 days", x.File, x.Use, day(x.Cert.NotAfter))
			default:
				say(true, "%s, for %s: good until %s", x.File, x.Use, day(x.Cert.NotAfter))
			}
			continue
		}
		if why == "" {
			continue
		}
		if dryRun {
			all = append(all, request{x.name, x.File, why, ""})
			continue
		}
		key := x.Key
		if key == nil {
			made, err := makeKey(x.KeyFile, files)
			if err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
			key = made
		}
		csr, err := identity.Request(key, c.AgentName, x.Use)
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", x.File, err)
			return 1
		}
		all = append(all, request{x.name, x.File, why, string(csr)})
	}
	if ask && code == 0 {
		if err := json.NewEncoder(stdout).Encode(all); err != nil {
			return 1
		}
	}
	return code
}

// makeKey makes a key where there is none. One that is there and can't be read stays: it may be the one of a certificate.
func makeKey(path string, files agentconfig.Files) (*ecdsa.PrivateKey, error) {
	if _, err := files.FS.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s is there, and can't be used: see upkeep-agent check-config. Repair it, or delete it and run this again for a new one", path)
	}
	if err := checkDir(files, filepath.Dir(path)); err != nil {
		return nil, err
	}
	data, err := identity.NewKey()
	if err != nil {
		return nil, err
	}
	if err := durable.WriteFile(path, data); err != nil {
		return nil, err
	}
	return identity.Key(data)
}

// install puts what upkeep-ca sign printed for this machine in the files that the config names: the CA, its CRL, and
// the certificates. It checks all of them first, and installs none if one is wrong. The CA must be the one this machine
// has, if it has one, and the CRL no older than its own: else the CA's folder is another or old. Each certificate must be
// for this machine's name, its own key for that use, and the CA: one in the wrong file, or for another key, would leave
// the agent without one that works.
func install(path string, files agentconfig.Files, stdin io.Reader, stdout, stderr io.Writer) int {
	r := agentconfig.CheckFile(path, files)
	if !usable(path, r, "nothing is installed", stderr) {
		return 2
	}
	signed, err := identity.ReadSigned(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "stdin: %v\n", err)
		return 2
	}
	c, id, now := r.Config, r.Config.Identity(files), time.Now()
	if files.Now != nil {
		now = files.Now()
	}
	// Only a CA or CRL that isn't there is a new machine's. One that can't be used is compared with nothing, so it
	// isn't replaced.
	damaged, why := "", error(nil)
	switch {
	case id.CA == nil && !errors.Is(id.CAWhy, agentconfig.ErrNotExist):
		damaged, why = c.TLS.CA, id.CAWhy
	case id.CA != nil && id.CRLWhy != nil && !errors.Is(id.CRLWhy, agentconfig.ErrNotExist):
		damaged, why = c.TLS.CRL, id.CRLWhy
	}
	if damaged != "" {
		fix := fmt.Sprintf("Repair it; or, if the CA was made again on purpose, delete %s and %s", c.TLS.CA, c.TLS.CRL)
		if damaged == c.TLS.CRL {
			fix = "Repair it, or delete it: then the CRL that comes with the certificates is taken"
		}
		fmt.Fprintf(stderr, "%s can't be used: %v. %s. Nothing is installed\n", damaged, why, fix)
		return 1
	}
	had := id.CA                         // with the machine's CRL
	if had == nil && id.CRLFile != nil { // ca.pem is lost, and the CRL still says what was revoked
		if had, err = signed.Had(id.CRLFile); err != nil {
			fmt.Fprintf(stderr, lostCA, c.TLS.CA, c.TLS.CRL, err)
			return 1
		}
	}
	ca, err := signed.Trust(had)
	if err != nil {
		fmt.Fprintf(stderr, "%v. Nothing is installed\n", err)
		return 1
	}
	creds := map[string]agentconfig.Credential{"connection": id.Connection, "lease": id.Lease}
	type file struct {
		path, what string
		data       []byte
		had        []byte
	}
	caFile, crlFile := ca.Files()
	todo := []file{{c.TLS.CA, "the CA", caFile, id.CAFile}, {c.TLS.CRL, "what the CA has revoked", crlFile, id.CRLFile}}
	for _, s := range signed.Certificates {
		x, ok := creds[s.Use]
		if !ok {
			fmt.Fprintf(stderr, "stdin: a certificate for %q; an agent has one for connection and one for lease. Nothing is installed\n", s.Use)
			return 1
		}
		if errors.Is(x.Why, agentconfig.ErrSharedKey) {
			fmt.Fprintf(stderr, "%s, for %s: %v. Delete %s, and ask again with upkeep-agent certificates --requests. Nothing is installed\n",
				x.File, x.Use, x.Why, x.KeyFile)
			return 1
		}
		data, err := ca.Installable(s, c.AgentName, x.Use, x.Key, now)
		if err != nil {
			fmt.Fprintf(stderr, "%s, for %s: %v. Nothing is installed\n", x.File, x.Use, err)
			return 1
		}
		todo = append(todo, file{x.File, "for " + x.Use.String(), data, x.CertData})
	}
	for _, f := range todo {
		if err := checkDir(files, filepath.Dir(f.path)); err != nil {
			fmt.Fprintf(stderr, "%v. Nothing is installed\n", err)
			return 1
		}
	}
	changed := 0
	for _, f := range todo {
		if bytes.Equal(f.data, f.had) {
			continue
		}
		if err := durable.WriteReadable(f.path, f.data); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s, %s: installed\n", f.path, f.what)
		changed++
	}
	if changed > 0 {
		fmt.Fprintln(stdout, "The agent uses them once it is restarted: sudo systemctl restart upkeep-agent")
		return 0
	}
	// Also when a run before this one installed them, and the agent wasn't restarted since.
	if what := agentChanged(); what != "" {
		fmt.Fprintf(stdout, "The files are in place already, but the agent doesn't use all of them yet: %s\n", what)
		return 0
	}
	fmt.Fprintln(stdout, "Nothing has changed: this machine has all of it already")
	return 0
}

// lostCA says that a machine has a CRL that can't be compared with the one that came.
const lostCA = "%[1]s isn't there, and %[2]s can't be checked with the CA that came: %[3]v. Put this machine's own CA back in %[1]s; or, if " +
	"the CA was made again on purpose, delete %[2]s. Nothing is installed\n"

// agentChanged is what the running agent says has changed since it started, or "" if nothing has or it doesn't answer.
// Tests replace it.
var agentChanged = func() string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	changed := ""
	agent.Ask(ctx, agentconfig.Socket, agent.Request{Do: agent.DoStatus}, func(m agent.Message) {
		if m.Kind == agent.State && m.Status != nil {
			changed = m.Status.Changed
		}
	})
	return changed
}

// usable says whether the config can be used, and if not, why, and what therefore isn't done.
func usable(path string, r *agentconfig.Report, what string, stderr io.Writer) bool {
	if r.Config == nil {
		fmt.Fprintf(stderr, "%s; %s\n", r.Problems[0], what)
		return false
	}
	if r.OK() {
		return true
	}
	n := len(r.Problems)
	fmt.Fprintf(stderr, "%s: %d %s; the agent can't use it, so %s\n", path, n, plural(n, "problem", "problems"), what)
	for _, p := range r.Problems {
		fmt.Fprintf(stderr, "  %s\n", p)
	}
	return false
}

// checkDir checks the directory of the machine's certificates, and says how to make it when it isn't there.
func checkDir(files agentconfig.Files, dir string) error {
	err := files.CheckDir(dir)
	if errors.Is(err, agentconfig.ErrNotExist) {
		return fmt.Errorf("%w: make it, root's, mode 0755", err)
	}
	return err
}
