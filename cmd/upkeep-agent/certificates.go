package main

import (
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"time"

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
	r := agentconfig.CheckFile(path, files)
	if r.Config == nil {
		fmt.Fprintf(stderr, "%s\n", r.Problems[0])
		return 2
	}
	// The agent wouldn't start with it, and a certificate asked for by it may be for the wrong file or the wrong key.
	if !r.OK() {
		for _, p := range r.Problems {
			fmt.Fprintf(stderr, "%s\n", p)
		}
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
	case ask && id.CA == nil:
		// Nothing can be checked, so it would ask for both on every run.
		fmt.Fprintf(stderr, "%s, the CA: %v. Without it no certificate can be checked, so none is asked for\n", c.TLS.CA, id.CAWhy)
		return 1
	case ask:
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
	if err := files.CheckDir(filepath.Dir(path)); err != nil {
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
