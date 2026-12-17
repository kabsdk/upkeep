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
	For string `json:"for"`  // connection or lease
	To  string `json:"file"` // where the certificate goes
	Why string `json:"why"`
	CSR string `json:"csr"`
}

// certificates says how it is with the machine's two certificates, and with ask, what the CA has to sign. Then it makes the
// keys that aren't there. They never leave the machine.
func certificates(path string, files agentconfig.Files, ask bool, stdout, stderr io.Writer) int {
	r := agentconfig.CheckFile(path, files)
	if r.Config == nil {
		fmt.Fprintf(stderr, "%s\n", r.Problems[0])
		return 2
	}
	id, now := r.Config.Identity(files), time.Now()
	if files.Now != nil {
		now = files.Now()
	}
	code, all := 0, []request{}
	for _, x := range []struct {
		name string
		agentconfig.Credential
	}{{"connection", id.Connection}, {"lease", id.Lease}} {
		why := ""
		switch {
		case errors.As(x.Why, new(*identity.RevokedError)):
			// Whoever revoked it doesn't want this machine to have another one before it has been rebuilt.
			fmt.Fprintf(stderr, "%s: %v. Rebuild the machine: then it gets new keys and certificates\n", x.File, x.Why)
			code = 1
			continue
		case x.Why != nil:
			why = x.Why.Error()
		case x.Cert.NotAfter.Before(now.Add(renewBefore)):
			why = "it expires on " + x.Cert.NotAfter.Local().Format(time.DateOnly)
		}
		if !ask {
			if x.Why != nil {
				fmt.Fprintf(stderr, "%s, for %s: %s\n", x.File, x.Use, why)
				code = 1
			} else {
				fmt.Fprintf(stdout, "%s, for %s: good until %s\n", x.File, x.Use, x.Cert.NotAfter.Local().Format(time.DateOnly))
			}
			continue
		}
		if why == "" {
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
		csr, err := identity.Request(key, r.Config.AgentName, x.Use)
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
