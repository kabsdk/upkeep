package main

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/kabsdk/upkeep/internal/agentconfig"
	"github.com/kabsdk/upkeep/internal/durable"
	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/server"
)

// renewBefore is how long before its certificate expires the server asks for the next one, as an agent does.
const renewBefore = 60 * 24 * time.Hour

// request is what the server wants signed, for whoever has the CA's key. It is what an agent asks, for one more use.
type request struct {
	Use string `json:"use"`  // server
	To  string `json:"file"` // where the certificate goes
	Why string `json:"why"`
	CSR string `json:"csr,omitempty"` // none when it only says what it would ask for
}

// lookupUser finds the server's own user. Tests change it.
var lookupUser = user.Lookup

// certificates says how it is with the CA, the list of what the CA has revoked, and the server's certificate. With ask,
// it says instead, as JSON, what the CA has to sign, once it has made the key if there is none. That is the server
// user's, and never leaves the machine. With dryRun too, it makes nothing, and says only what it would ask for.
func certificates(path string, files agentconfig.Files, ask, dryRun bool, stdout, stderr io.Writer) int {
	cfg, err := server.ReadConfig(path, files)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}
	now := time.Now()
	if files.Now != nil {
		now = files.Now()
	}
	day := func(t time.Time) string { return t.Local().Format(time.DateOnly) }
	code := 0
	say := func(good bool, format string, a ...any) {
		w := stdout
		if !good {
			w, code = stderr, 1
		}
		fmt.Fprintf(w, format+"\n", a...)
	}
	tls := cfg.TLS
	ca, err := readCA(tls, files)
	switch {
	case ask && ca == nil:
		// Nothing can be checked, so it would ask on every run.
		fmt.Fprintf(stderr, "%s, the CA: %v. Without it no certificate can be checked, so none is asked for\n", tls.CA, err)
		return 1
	case ask:
	case ca == nil:
		say(false, "%s, the CA: %v", tls.CA, err)
	case now.After(ca.Until()):
		say(false, "%s, the CA: it expired on %s, and this machine's clock says %s", tls.CA, day(ca.Until()), day(now))
	default:
		say(true, "%s, the CA: good until %s", tls.CA, day(ca.Until()))
	}
	switch crl := readCRL(ca, tls, files); {
	case ask || ca == nil:
	case crl != nil:
		say(false, "%s, what the CA has revoked: %v; until it can be used, the server takes no agent", tls.CRL, crl)
	case ca.Revoked() == 1:
		say(true, "%s, what the CA has revoked: 1 certificate", tls.CRL)
	default:
		say(true, "%s, what the CA has revoked: %d certificates", tls.CRL, ca.Revoked())
	}
	key, keyWhy := readKey(tls, files)
	if errors.Is(keyWhy, fs.ErrPermission) {
		// Only the server's user and root can read it: it isn't a key that can't be used.
		fmt.Fprintf(stderr, "%s can't be read as user %d; run this as root\n", tls.Key, os.Geteuid())
		return 2
	}
	cert, why := readCert(tls, files)
	switch {
	case why != nil:
	case ca == nil:
		why = errors.New("there is no CA to check it")
	default:
		why = ca.Check(cert, cfg.Name, identity.Server, now)
	}
	if why == nil && key != nil && !key.PublicKey.Equal(cert.PublicKey) {
		why = fmt.Errorf("it is for another key than the one in %s", tls.Key)
	}
	if errors.As(why, new(*identity.RevokedError)) {
		// Whoever revoked it doesn't want this machine to have another one before it has been rebuilt.
		say(false, "%s: %v. Rebuild the machine: then it gets a new key and certificate", tls.Cert, why)
		return code
	}
	if !ask {
		switch {
		case why != nil:
			say(false, "%s, for %s: %v", tls.Cert, identity.Server, why)
		case keyWhy != nil:
			say(false, "%s, the key: %v", tls.Key, keyWhy)
		case cert.NotAfter.Before(now.Add(agentconfig.WarnBefore)):
			say(true, "%s, for %s: good until %s, which is within 30 days", tls.Cert, identity.Server, day(cert.NotAfter))
		default:
			say(true, "%s, for %s: good until %s", tls.Cert, identity.Server, day(cert.NotAfter))
		}
		return code
	}
	all := []request{}
	switch {
	case why != nil:
		all = append(all, request{"server", tls.Cert, why.Error(), ""})
	case keyWhy != nil:
		all = append(all, request{"server", tls.Cert, "the key: " + keyWhy.Error(), ""})
	case cert.NotAfter.Before(now.Add(renewBefore)):
		all = append(all, request{"server", tls.Cert, "it expires on " + day(cert.NotAfter), ""})
	}
	if len(all) > 0 && !dryRun {
		if key == nil {
			if key, err = makeKey(tls.Key, files, keyWhy); err != nil {
				fmt.Fprintf(stderr, "%v\n", err)
				return 1
			}
		}
		csr, err := identity.Request(key, cfg.Name, identity.Server)
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", tls.Cert, err)
			return 1
		}
		all[0].CSR = string(csr)
	}
	if err := json.NewEncoder(stdout).Encode(all); err != nil {
		return 1
	}
	return 0
}

func readCA(tls server.TLS, files agentconfig.Files) (*identity.CA, error) {
	data, err := files.ReadFile(tls.CA)
	if err != nil {
		return nil, err
	}
	return identity.ReadCA(data)
}

// readCRL reads the CRL into ca, and says why it can't.
func readCRL(ca *identity.CA, tls server.TLS, files agentconfig.Files) error {
	if ca == nil {
		return errors.New("there is no CA to check it")
	}
	data, err := files.ReadFile(tls.CRL)
	if err != nil {
		return err
	}
	return ca.ReadCRL(data)
}

func readCert(tls server.TLS, files agentconfig.Files) (*x509.Certificate, error) {
	data, err := files.ReadFile(tls.Cert)
	if err != nil {
		return nil, err
	}
	return identity.ReadCertificate(data)
}

func readKey(tls server.TLS, files agentconfig.Files) (*ecdsa.PrivateKey, error) {
	data, err := files.ReadKey(tls.Key)
	if err != nil {
		return nil, err
	}
	return identity.Key(data)
}

// makeKey makes the server's key, for its own user, where there is none. One that is there and can't be used stays: it
// may be the one of the certificate.
func makeKey(path string, files agentconfig.Files, why error) (*ecdsa.PrivateKey, error) {
	if _, err := files.FS.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s is there, and can't be used: %v. Repair it, or delete it and run this again for a new one", path, why)
	}
	u, err := lookupUser(server.User)
	if err != nil {
		return nil, fmt.Errorf("there is no user %s, who would own the key. Make it first", server.User)
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil || uid == 0 {
		return nil, fmt.Errorf("user %s has the user ID %q; it needs one of its own", server.User, u.Uid)
	}
	if err := files.CheckDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	data, err := identity.NewKey()
	if err != nil {
		return nil, err
	}
	if err := durable.WriteFileFor(path, data, uid); err != nil {
		return nil, err
	}
	return identity.Key(data)
}
