package main

import (
	"bytes"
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
	case ask: // without a CA, as on a new machine, it asks: the CA comes with the certificate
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
	default:
		if n := ca.Revoked(); n == 1 {
			say(true, "%s, what the CA has revoked: 1 certificate", tls.CRL)
		} else {
			say(true, "%s, what the CA has revoked: %d certificates", tls.CRL, n)
		}
		for _, name := range ca.WithoutCRL() {
			say(false, "%s: it has no CRL of %s, which is in %s; until it has, the server takes no agent with a certificate of that CA. "+
				"Put that CA's crl.pem in it too, below what is there", tls.CRL, name, tls.CA)
		}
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
	if err := checkDir(files, filepath.Dir(path)); err != nil {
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

// install puts what upkeep-ca sign --server printed in the files that the config names: the CA, its CRL, and the
// server's certificate, once it has checked them as an agent does, against the server's name and its own key.
func install(path string, files agentconfig.Files, stdin io.Reader, stdout, stderr io.Writer) int {
	cfg, err := server.ReadConfig(path, files)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 2
	}
	signed, err := identity.ReadSigned(stdin)
	if err != nil {
		fmt.Fprintf(stderr, "stdin: %v\n", err)
		return 2
	}
	now := time.Now()
	if files.Now != nil {
		now = files.Now()
	}
	tls := cfg.TLS
	// Only a CA or CRL that isn't there is a new machine's. One that can't be used is compared with nothing, so it
	// isn't replaced.
	had, caWhy := readCA(tls, files)
	damaged, why := "", caWhy
	if had == nil && !errors.Is(caWhy, agentconfig.ErrNotExist) {
		damaged = tls.CA
	}
	if had != nil {
		if why = readCRL(had, tls, files); why != nil && !errors.Is(why, agentconfig.ErrNotExist) {
			damaged = tls.CRL
		}
	}
	if damaged != "" {
		fix := fmt.Sprintf("Repair it; or, if the CA was made again on purpose, delete %s and %s", tls.CA, tls.CRL)
		if damaged == tls.CRL {
			fix = "Repair it, or delete it: then the CRL that comes with the certificates is taken"
		}
		fmt.Fprintf(stderr, "%s can't be used: %v. %s. Nothing is installed\n", damaged, why, fix)
		return 1
	}
	if crl, err := files.ReadFile(tls.CRL); had == nil && !errors.Is(err, agentconfig.ErrNotExist) {
		// ca.pem is lost, and the CRL still says what was revoked.
		if err == nil {
			had, err = signed.Had(crl)
		}
		if err != nil {
			fmt.Fprintf(stderr, "%[1]s isn't there, and %[2]s can't be checked with the CA that came: %[3]v. Put this machine's own CA back in "+
				"%[1]s; or, if the CA was made again on purpose, delete %[2]s. Nothing is installed\n", tls.CA, tls.CRL, err)
			return 1
		}
	}
	ca, err := signed.Trust(had)
	if err != nil {
		fmt.Fprintf(stderr, "%v. Nothing is installed\n", err)
		return 1
	}
	key, keyWhy := readKey(tls, files)
	if errors.Is(keyWhy, fs.ErrPermission) {
		fmt.Fprintf(stderr, "%s can't be read as user %d; run this as root\n", tls.Key, os.Geteuid())
		return 2
	}
	type file struct {
		path, what string
		data       []byte
	}
	caFile, crlFile := ca.Files()
	todo := []file{{tls.CA, "the CA", caFile}, {tls.CRL, "what the CA has revoked", crlFile}}
	for _, s := range signed.Certificates {
		if s.Use != "server" {
			fmt.Fprintf(stderr, "stdin: a certificate for %q; the Upkeep server has one, for server. Nothing is installed\n", s.Use)
			return 1
		}
		data, err := ca.Installable(s, cfg.Name, identity.Server, key, now)
		if err != nil {
			fmt.Fprintf(stderr, "%s, for %s: %v. Nothing is installed\n", tls.Cert, identity.Server, err)
			return 1
		}
		todo = append(todo, file{tls.Cert, "for " + identity.Server.String(), data})
	}
	for _, f := range todo {
		if err := checkDir(files, filepath.Dir(f.path)); err != nil {
			fmt.Fprintf(stderr, "%v. Nothing is installed\n", err)
			return 1
		}
	}
	changed := 0
	for _, f := range todo {
		if was, err := files.ReadFile(f.path); err == nil && bytes.Equal(was, f.data) {
			continue
		}
		if err := durable.WriteReadable(f.path, f.data); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s, %s: installed\n", f.path, f.what)
		changed++
	}
	switch {
	case changed == 0:
		fmt.Fprintln(stdout, "Nothing has changed: the server has all of it already")
	case len(signed.Certificates) > 0:
		fmt.Fprintln(stdout, "The server uses its certificate once it is restarted: sudo systemctl restart upkeep-server")
	}
	return 0
}

// checkDir checks the directory of the server's certificate, and says how to make it when it isn't there.
func checkDir(files agentconfig.Files, dir string) error {
	err := files.CheckDir(dir)
	if errors.Is(err, agentconfig.ErrNotExist) {
		return fmt.Errorf("%w: make it, root's, mode 0755", err)
	}
	return err
}
