// Package ca is Upkeep's CA, for whoever deploys the machines (decision 15). It makes the CA, signs what a machine asks
// for once it has checked that the machine asks for its own name and one use and nothing else, and revokes.
//
// Its directory isn't secret, and belongs with the deployment's other files, such as in git: ca.pem, crl.pem, every
// certificate that it signed in issued/MACHINE/, and the revoked ones in revoked/. A machine with revoked certificates
// and none issued gets nothing more until it has been rebuilt. The key is secret, and is in a file of its own, never in
// the directory. Whoever can change the directory may plant links in it, so nothing in it is followed.
//
// The directory may be wrong, as after a conflict in git or a commit that left something out. So the CRL is given out
// only if it revokes all that is in revoked/, and something is signed only if each revoked certificate is there to be
// compared with. The number of a certificate is in its file's name, and is all that revoking it takes. A revocation may be
// in crl.pem alone, so nothing takes that for empty when it is missing, and both sides of a conflict in it count.
package ca

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
)

// How long the CA, a certificate and the CRL are good for.
const (
	caYears  = 10
	certDays = 365
	crlDays  = 3650
)

// Uses are the uses that a request names, as `certificates --requests` writes them.
var Uses = map[string]identity.Use{"connection": identity.Connection, "lease": identity.LeaseMessages, "server": identity.Server}

// machineName is a machine's full DNS name, in lower case.
var machineName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// CA is the CA's directory, with its key.
type CA struct {
	dir  string
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// Init makes a CA: a new key in keyFile, which only its owner can read, and dir/ca.pem and an empty dir/crl.pem. It
// refuses a directory that has a CA, and a key file that is there.
func Init(dir, keyFile string, now time.Time) error {
	if err := outside(keyFile, dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(dir, "ca.pem")); err == nil {
		return fmt.Errorf("%s has a CA already. A new one would take back every revocation, and every machine would need new "+
			"certificates", dir)
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return err
	}
	if err := writeNew(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return err
	}
	tmpl := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: "Upkeep CA"},
		NotBefore: now.AddDate(0, 0, -1), NotAfter: now.AddDate(caYears, 0, 0), IsCA: true, BasicConstraintsValid: true,
		MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	for _, d := range []string{"issued", "revoked"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	if err := writeNew(filepath.Join(dir, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	return (&CA{dir, cert, k}).signCRL(now, nil)
}

// Open opens a CA's directory with its key, which must be the key of its ca.pem, and readable by its owner alone.
func Open(dir, keyFile string) (*CA, error) {
	if err := outside(keyFile, dir); err != nil {
		return nil, err
	}
	fi, err := os.Stat(keyFile)
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s has mode %04o: the CA's key must be readable by its owner alone", keyFile, fi.Mode().Perm())
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	key, err := identity.Key(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyFile, err)
	}
	data, err = readFile(filepath.Join(dir, "ca.pem"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s has no ca.pem: upkeep-ca init makes a CA, the first time. If this is an old or lost "+
			"copy of the directory, take the one that is up to date", dir)
	}
	if err != nil {
		return nil, err
	}
	cert, err := identity.ReadCertificate(data)
	if err != nil {
		return nil, fmt.Errorf("%s/ca.pem: %w", dir, err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, fmt.Errorf("%s isn't the key of %s/ca.pem", keyFile, dir)
	}
	return &CA{dir, cert, key}, nil
}

// Request is one certificate that a machine asks for, as `certificates --requests` writes it.
type Request struct {
	Use string `json:"use"`
	CSR string `json:"csr"`
}

// Signed is what the CA gives a machine: its own certificate, its CRL, and what it signed for the machine.
type Signed = identity.Signed

// Sign checks what a machine asks for and signs it, for a year. The machine may be in somebody else's hands, so the
// request must be for its own name and one of the uses that it may have, and for nothing else; else nothing is signed.
// The server's use is only for the Upkeep server, server says. A machine that was revoked gets nothing until rebuilt
// says that it has been rebuilt. Each certificate is kept in issued/ before it is given out, so that it can be revoked.
// Without requests the machine only gets the CRL, which must revoke all that was revoked.
func (ca *CA) Sign(machine string, reqs []Request, server, rebuilt bool, now time.Time) (*Signed, error) {
	if !machineName.MatchString(machine) || len(machine) > 253 {
		return nil, fmt.Errorf("%q isn't a machine's full name in lower case, such as ldap01.example.com", machine)
	}
	if now.After(ca.cert.NotAfter) {
		return nil, fmt.Errorf("the CA in %s ended on %s, and nobody takes what it signs any more. Make a new one, in another "+
			"directory, with upkeep-ca init, and replace this one on every machine", ca.dir, ca.cert.NotAfter.Local().Format(time.DateOnly))
	}
	unlock, err := ca.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	crl, err := ca.crl()
	if err != nil {
		return nil, err
	}
	revoked, err := ca.revoked()
	if err != nil {
		return nil, err
	}
	if left := unlisted(revoked, crl); len(left) > 0 {
		return nil, fmt.Errorf("%[1]s/crl.pem doesn't revoke %[2]d of the certificates in %[1]s/revoked, such as %[3]q: as after a "+
			"conflict in git, or a revoke that was cut off. Sign it again with all of them, with upkeep-ca crl %[1]s --key FILE, and "+
			"commit it. Nothing is signed", ca.dir, len(left), filepath.Base(left[0].file))
	}
	blocked, err := ca.blocked(machine, crl)
	if err != nil {
		return nil, err
	}
	if blocked && !rebuilt {
		return nil, fmt.Errorf("%s was revoked, and gets no certificate until it has been rebuilt: then sign with --rebuilt",
			machine)
	}
	var issued []*x509.Certificate
	if len(reqs) > 0 {
		if err := ca.known(revoked, crl); err != nil {
			return nil, err
		}
		if issued, err = ca.issued(); err != nil {
			return nil, err
		}
	}
	may := []string{"connection", "lease"}
	if server {
		may = []string{"server"}
	}
	var csrs []*x509.CertificateRequest
	seen := map[string]bool{}
	for _, r := range reqs {
		// First what a person mixes up, then what only somebody who changed the machine would ask for.
		switch {
		case r.CSR == "":
			return nil, errors.New("there is no request in them: they are what --dry-run prints. Run certificates --requests " +
				"without --dry-run")
		case !server && r.Use == "server":
			return nil, fmt.Errorf("these ask for the Upkeep server's certificate. If %[1]s is the Upkeep server, and "+
				"upkeep-server certificates --requests printed them there, sign them with --server. If upkeep certificates "+
				"printed them, somebody has changed %[1]s: find out who, and revoke it if it may have been broken into", machine)
		case server && (r.Use == "connection" || r.Use == "lease"):
			return nil, errors.New("these ask for an agent's certificates, and --server signs only the Upkeep server's: sign " +
				"them without --server")
		case !slices.Contains(may, r.Use) || seen[r.Use]:
			return nil, fmt.Errorf("%s asks for a certificate for %q, which it may not have, or twice. Upkeep never does "+
				"that, so find out who has changed something on it, and revoke it if it may have been broken into", machine,
				printable(r.Use))
		}
		seen[r.Use] = true
		csr, err := check(machine, Uses[r.Use], r.CSR)
		if other := whose(r.CSR); err != nil && other != "" && other != machine {
			// Never sign them for the other name: whoever changed this machine may have made them.
			return nil, fmt.Errorf("these ask for certificates for %[2]s, not for %[1]s. Run certificates --requests on "+
				"%[1]s again, and sign what it prints. If this file did come from %[1]s, somebody has changed it: find out "+
				"who, and revoke it if it may have been broken into", machine, printable(other))
		}
		if err != nil {
			return nil, fmt.Errorf("%s asks for a certificate that isn't just its own for %s: %w. Upkeep never does that, "+
				"so find out who has changed something on it, and revoke it if it may have been broken into", machine, r.Use, err)
		}
		key := csr.PublicKey.(*ecdsa.PublicKey)
		if slices.ContainsFunc(revoked, func(x revokedFile) bool { return x.cert != nil && key.Equal(x.cert.PublicKey) }) {
			return nil, fmt.Errorf("%s asks for a certificate for %s with a key that a revoked certificate has. Whoever "+
				"has that key may be in the machine: rebuild it, and it makes new keys", machine, r.Use)
		}
		// Whoever has a key speaks for each name and use that it was signed for. What the certificate says counts, and not
		// where its file is: somebody else may have put it there.
		i := slices.IndexFunc(issued, func(c *x509.Certificate) bool {
			return key.Equal(c.PublicKey) && c.CheckSignatureFrom(ca.cert) == nil &&
				!(slices.Equal(c.DNSNames, []string{machine}) && Uses[r.Use].Is(c))
		})
		if i >= 0 {
			return nil, fmt.Errorf("%[1]s asks for a certificate for %[2]s with the key that %[3]s has for %[4]s. Each machine has "+
				"its own, and one for each use. A machine that was copied from another or renamed still has the old ones: on %[1]s "+
				"delete the key for %[2]s, and run certificates --requests again, which makes another", machine, r.Use,
				strings.Join(issued[i].DNSNames, ", "), useOf(issued[i]))
		}
		if slices.ContainsFunc(csrs, func(c *x509.CertificateRequest) bool { return key.Equal(c.PublicKey) }) {
			return nil, fmt.Errorf("%[1]s asks with one key for two certificates, and each use has a key of its own. On %[1]s "+
				"delete the key for %[2]s, and run certificates --requests again, which makes another", machine, r.Use)
		}
		csrs = append(csrs, csr)
	}
	out := []identity.Certificate{}
	for i, r := range reqs {
		c, err := ca.issue(machine, Uses[r.Use], csrs[i].PublicKey, now)
		if err != nil {
			return nil, err
		}
		file := filepath.Join(ca.dir, "issued", machine, fmt.Sprintf("%s-%s.pem", r.Use, c.SerialNumber.String()))
		data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
		if err := ca.makeDir("issued", "issued/"+machine); err != nil {
			return nil, err
		}
		if err := writeNew(file, data, 0o644); err != nil {
			return nil, err
		}
		out = append(out, identity.Certificate{Use: r.Use, Certificate: string(data)})
	}
	return &Signed{CA: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})),
		CRL: string(pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: crl.Raw})), Certificates: out}, nil
}

// blocked says whether machine was revoked and hasn't been signed for since: it has revoked certificates, and none
// issued.
func (ca *CA) blocked(machine string, crl *x509.RevocationList) (bool, error) {
	revoked, err := ca.revokedOf(machine)
	if err != nil || len(revoked) == 0 {
		return false, err
	}
	issued, err := ca.issuedOf(machine)
	if err != nil {
		return false, err
	}
	// Only a certificate that this CA signed for the machine since, and hasn't revoked, says that it was rebuilt: not
	// a stray file, such as an editor's backup.
	for _, e := range issued {
		if !e.Type().IsRegular() || !issuedName.MatchString(e.Name()) {
			continue
		}
		data, err := readFile(filepath.Join(ca.dir, "issued", machine, e.Name()))
		if err != nil {
			return false, err
		}
		c, err := identity.ReadCertificate(data)
		if err != nil || c.CheckSignatureFrom(ca.cert) != nil || !slices.Equal(c.DNSNames, []string{machine}) {
			continue
		}
		if !revokes(crl, c.SerialNumber) {
			return false, nil
		}
	}
	return true, nil
}

// revokes says whether a CRL revokes the certificate with that number. Without a CRL nothing is revoked.
func revokes(crl *x509.RevocationList, serial *big.Int) bool {
	return crl != nil && slices.ContainsFunc(crl.RevokedCertificateEntries, func(e x509.RevocationListEntry) bool {
		return e.SerialNumber.Cmp(serial) == 0
	})
}

// issuedName is a file in issued/MACHINE: the certificate's use and serial number.
var issuedName = regexp.MustCompile(`^(connection|lease|server)-[0-9]+\.pem$`)

// machineOf says whether a name in the directory is a machine's, or what a person writes when nobody knows the machine.
// Others go in no message as they are, and in no command to paste.
func machineOf(name string) bool { return name == "unknown" || machineName.MatchString(name) }

// issued reads every certificate in issued/, but for those that somebody wrote down as lost.
func (ca *CA) issued() ([]*x509.Certificate, error) {
	if err := ca.plainDir("issued"); err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(filepath.Join(ca.dir, "issued"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var all []*x509.Certificate
	for _, d := range dirs {
		if d.Type().IsRegular() || strings.HasPrefix(d.Name(), ".") {
			continue
		}
		if !machineOf(d.Name()) {
			return nil, fmt.Errorf("%s/issued has %q, which isn't a machine's name. The directory holds only what the CA signed: move it out",
				ca.dir, d.Name())
		}
		files, err := ca.issuedOf(d.Name())
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if !issuedName.MatchString(f.Name()) {
				continue
			}
			path := filepath.Join(ca.dir, "issued", d.Name(), f.Name())
			c, err := readCertificate(path)
			if err != nil {
				return nil, damaged(path, err)
			}
			if c != nil {
				all = append(all, c)
			}
		}
	}
	return all, nil
}

// useOf is the name of what a certificate is good for.
func useOf(c *x509.Certificate) string {
	for name, use := range Uses {
		if use.Is(c) {
			return name
		}
	}
	return "nothing"
}

// lost is all that is in the file of a certificate that is gone for good. A person writes that. Its number is in the
// file's name, so it can still be revoked.
const lost = "lost"

// readCertificate reads a certificate's file in the directory, or gives nil if the certificate is lost.
func readCertificate(path string) (*x509.Certificate, error) {
	data, err := readFile(path)
	if err != nil || string(bytes.TrimSpace(data)) == lost {
		return nil, err
	}
	return identity.ReadCertificate(data)
}

// damaged says what to do about a certificate's file that can't be used.
func damaged(path string, err error) error {
	return fmt.Errorf("%[1]s can't be used: %[2]w. Take it as it was before, from git. If it is gone for good: echo %[3]s >%[1]s. "+
		"Until then no certificate is signed", path, err, lost)
}

// issuedOf is what is in issued/MACHINE, every file and link but dotfiles: whatever isn't a plain certificate there is
// an error later, not a reason to sign again.
func (ca *CA) issuedOf(machine string) ([]fs.DirEntry, error) {
	for _, d := range []string{"issued", "issued/" + machine} {
		if err := ca.plainDir(d); err != nil {
			return nil, err
		}
	}
	all, err := os.ReadDir(filepath.Join(ca.dir, "issued", machine))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return slices.DeleteFunc(all, func(e fs.DirEntry) bool { // such as .gitkeep
		return strings.HasPrefix(e.Name(), ".")
	}), err
}

// revokedName is a revoked certificate's file: its machine, its use and its serial number.
var revokedName = regexp.MustCompile(`^(.+)-(connection|lease|server)-([0-9]+)\.pem$`)

// revokedOf is the files of machine's revoked certificates.
func (ca *CA) revokedOf(machine string) ([]string, error) {
	all, err := ca.revokedFiles()
	var mine []string
	for _, f := range all {
		if m := revokedName.FindStringSubmatch(filepath.Base(f)); m != nil && m[1] == machine {
			mine = append(mine, f)
		}
	}
	return mine, err
}

// revokedFiles is every file in revoked/.
func (ca *CA) revokedFiles() ([]string, error) {
	if err := ca.plainDir("revoked"); err != nil {
		return nil, err
	}
	all, err := os.ReadDir(filepath.Join(ca.dir, "revoked"))
	if errors.Is(err, fs.ErrNotExist) { // git keeps no empty directory
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range all {
		if strings.HasPrefix(e.Name(), ".") { // such as .gitkeep, which git needs to keep the empty directory
			continue
		}
		files = append(files, filepath.Join(ca.dir, "revoked", e.Name()))
	}
	return files, nil
}

// revokedFile is a file in revoked/.
type revokedFile struct {
	file    string
	serials []*big.Int        // what the CRL revokes for it
	cert    *x509.Certificate // nil if it is lost, or bad
	bad     error             // why it isn't the certificate that its name says
}

// revoked reads every file in revoked/. One that is damaged, or has another certificate in it, stands for the number in
// its name: a revocation doesn't wait for a repair.
func (ca *CA) revoked() ([]revokedFile, error) {
	files, err := ca.revokedFiles()
	if err != nil {
		return nil, err
	}
	var all []revokedFile
	for _, f := range files {
		c, err := readCertificate(f)
		m := revokedName.FindStringSubmatch(filepath.Base(f))
		if m == nil {
			if c == nil {
				return nil, fmt.Errorf("%q isn't a certificate. The directory holds only the revoked ones: move it out", f)
			}
			all = append(all, revokedFile{f, []*big.Int{c.SerialNumber}, c, nil})
			continue
		}
		if !machineOf(m[1]) {
			return nil, fmt.Errorf("%q isn't named after a machine, as MACHINE-USE-NUMBER.pem. If it is a revoked certificate, give it the name "+
				"of its machine, or unknown; else move it out", f)
		}
		serial, _ := new(big.Int).SetString(m[3], 10)
		r := revokedFile{f, []*big.Int{serial}, c, err}
		if c != nil && c.CheckSignatureFrom(ca.cert) != nil {
			r.cert, r.bad = nil, errors.New("this CA didn't sign the certificate in it")
		} else if c != nil && (c.SerialNumber.Cmp(serial) != 0 || !slices.Equal(c.DNSNames, []string{m[1]})) {
			r.cert, r.bad = nil, errors.New("it is another certificate than its name says")
			if slices.Equal(c.DNSNames, []string{m[1]}) {
				r.serials = append(r.serials, c.SerialNumber) // also this machine's, so it is revoked too
			}
		}
		all = append(all, r)
	}
	return all, nil
}

// unlisted are those that the CRL doesn't revoke.
func unlisted(all []revokedFile, crl *x509.RevocationList) []revokedFile {
	return slices.DeleteFunc(slices.Clone(all), func(r revokedFile) bool {
		return !slices.ContainsFunc(r.serials, func(n *big.Int) bool { return !revokes(crl, n) })
	})
}

// known says why it isn't known whose certificates and keys were revoked, or nil if it is.
func (ca *CA) known(all []revokedFile, crl *x509.RevocationList) error {
	for _, r := range all {
		if r.bad != nil {
			return damaged(r.file, r.bad)
		}
	}
	var gone []string
	for _, e := range crl.RevokedCertificateEntries {
		if !slices.ContainsFunc(all, func(r revokedFile) bool {
			return slices.ContainsFunc(r.serials, func(n *big.Int) bool { return n.Cmp(e.SerialNumber) == 0 })
		}) {
			gone = append(gone, e.SerialNumber.String())
		}
	}
	if len(gone) == 0 {
		return nil
	}
	more := ""
	if n := len(gone) - 10; n > 0 {
		more = fmt.Sprintf(" and %d more", n)
	}
	return fmt.Errorf("%[1]s/crl.pem revokes certificates that aren't in %[1]s/revoked, so nobody knows which machine and which key "+
		"they were for: %[2]s%[3]s. In %[1]s, git log --all --name-only -- '*-%[4]s.pem' says where one was: put it in revoked as "+
		"MACHINE-USE-NUMBER.pem, and commit it. If it is gone for good: echo %[5]s >%[1]s/revoked/MACHINE-connection-%[4]s.pem, with "+
		"unknown for MACHINE if nobody knows it. Nothing is signed", ca.dir, strings.Join(gone[:min(10, len(gone))], ", "), more, gone[0], lost)
}

// check reads a request, and says what is wrong with it: anything but a P-256 key's own signature, for machine and use
// alone, as identity.Request makes it.
func check(machine string, use identity.Use, data string) (*x509.CertificateRequest, error) {
	b, rest := pem.Decode([]byte(data))
	if b == nil || b.Type != "CERTIFICATE REQUEST" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("not one certificate request as PEM")
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil {
		return nil, err
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, err
	}
	k, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || k.Curve != elliptic.P256() {
		return nil, errors.New("its key isn't a P-256 key")
	}
	cn := machine[:min(64, len(machine))]
	if len(csr.Subject.Names) != 1 || !csr.Subject.Names[0].Type.Equal(oidCN) || csr.Subject.Names[0].Value != cn {
		return nil, fmt.Errorf("its subject is %q, not CN=%s", printable(csr.Subject.String()), cn)
	}
	if !slices.Equal(csr.DNSNames, []string{machine}) || len(csr.EmailAddresses)+len(csr.IPAddresses)+len(csr.URIs) > 0 {
		return nil, fmt.Errorf("it asks for the names %q", printable(strings.Join(csr.DNSNames, ", ")))
	}
	eku, _ := asn1.Marshal([]asn1.ObjectIdentifier{usageOIDs[use]})
	wants := map[string]struct {
		critical bool
		value    []byte
	}{
		oidBasicConstraints.String(): {true, []byte{0x30, 0}},
		oidKeyUsage.String():         {true, []byte{0x03, 0x02, 0x07, 0x80}},
		oidExtKeyUsage.String():      {false, eku},
	}
	if len(csr.Extensions) != 4 {
		return nil, fmt.Errorf("it has %d extensions, not 4", len(csr.Extensions))
	}
	for _, e := range csr.Extensions {
		if e.Id.Equal(oidSubjectAltName) {
			continue
		}
		w, ok := wants[e.Id.String()]
		if !ok || e.Critical != w.critical || !bytes.Equal(e.Value, w.value) {
			return nil, fmt.Errorf("its extension %s isn't what Upkeep asks for", e.Id)
		}
		delete(wants, e.Id.String())
	}
	if len(wants) > 0 {
		return nil, errors.New("it leaves out an extension that Upkeep asks for")
	}
	return csr, nil
}

// whose is the one machine that a well-formed request is for, or "".
func whose(data string) string {
	b, _ := pem.Decode([]byte(data))
	if b == nil || b.Type != "CERTIFICATE REQUEST" {
		return ""
	}
	csr, err := x509.ParseCertificateRequest(b.Bytes)
	if err != nil || csr.CheckSignature() != nil || len(csr.DNSNames) != 1 || !machineName.MatchString(csr.DNSNames[0]) {
		return ""
	}
	return csr.DNSNames[0]
}

var (
	oidCN               = asn1.ObjectIdentifier{2, 5, 4, 3}
	oidSubjectAltName   = asn1.ObjectIdentifier{2, 5, 29, 17}
	oidBasicConstraints = asn1.ObjectIdentifier{2, 5, 29, 19}
	oidKeyUsage         = asn1.ObjectIdentifier{2, 5, 29, 15}
	oidExtKeyUsage      = asn1.ObjectIdentifier{2, 5, 29, 37}
	usageOIDs           = map[identity.Use]asn1.ObjectIdentifier{
		identity.Connection:    {1, 3, 6, 1, 5, 5, 7, 3, 2},
		identity.LeaseMessages: {1, 3, 6, 1, 5, 5, 7, 3, 36},
		identity.Server:        {1, 3, 6, 1, 5, 5, 7, 3, 1},
	}
)

// issue signs a certificate for machine and use, for a year from an hour ago, for a machine whose clock is behind, and
// never past the CA's own end.
func (ca *CA) issue(machine string, use identity.Use, pub any, now time.Time) (*x509.Certificate, error) {
	tmpl := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: machine[:min(64, len(machine))]},
		DNSNames: []string{machine}, NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(0, 0, certDays),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature}
	if tmpl.NotAfter.After(ca.cert.NotAfter) {
		tmpl.NotAfter = ca.cert.NotAfter
	}
	switch use {
	case identity.Connection:
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	case identity.Server:
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	case identity.LeaseMessages:
		tmpl.UnknownExtKeyUsage = []asn1.ObjectIdentifier{usageOIDs[use]}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, pub, ca.key)
	if err != nil {
		return nil, err
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	if !use.Is(c) {
		return nil, fmt.Errorf("the certificate signed for %s isn't good for %s alone", machine, use)
	}
	return c, nil
}

// Revoke revokes every certificate signed for machine, signs the CRL again, and signs nothing more for it until it has
// been rebuilt. It says how many the CRL didn't revoke before. It goes by the numbers in the files' names, so a file that is
// damaged, or has another CA's certificate, doesn't stop it: odd says what is wrong with each of those. Run again after it
// was cut off, it does the rest.
func (ca *CA) Revoke(machine string, now time.Time) (n int, odd []error, err error) {
	if !machineName.MatchString(machine) {
		return 0, nil, fmt.Errorf("%q isn't a machine's full name in lower case", machine)
	}
	unlock, err := ca.lock()
	if err != nil {
		return 0, nil, err
	}
	defer unlock()
	issued := filepath.Join(ca.dir, "issued", machine)
	files, err := ca.issuedOf(machine)
	if err != nil {
		return 0, nil, err
	}
	revokedBefore, err := ca.revokedOf(machine)
	if err != nil {
		return 0, nil, err
	}
	// All that signing the CRL again reads is read before anything is moved, and so is every certificate: a revocation
	// doesn't stop half done.
	old, err := ca.crl()
	if err != nil {
		return 0, nil, err
	}
	if _, err := ca.revoked(); err != nil {
		return 0, nil, err
	}
	if len(files) == 0 && len(revokedBefore) == 0 {
		return 0, nil, fmt.Errorf("the CA has signed nothing for %s. Check the name, and that %s is the directory that is up to "+
			"date", machine, ca.dir)
	}
	if err := ca.makeDir("revoked"); err != nil {
		return 0, nil, err
	}
	for _, f := range files {
		if !f.Type().IsRegular() || !issuedName.MatchString(f.Name()) {
			return 0, nil, fmt.Errorf("%s has %q, which isn't a certificate that the CA signed: the directory holds only those, so move it "+
				"out and revoke again. Nothing is revoked yet", issued, f.Name())
		}
	}
	for _, f := range files {
		if err := os.Rename(filepath.Join(issued, f.Name()), filepath.Join(ca.dir, "revoked", machine+"-"+f.Name())); err != nil {
			return 0, nil, fmt.Errorf("%w. Nothing is revoked yet: revoke again", err)
		}
	}
	all, err := ca.revoked()
	if err != nil {
		return 0, nil, err
	}
	for _, r := range all {
		if m := revokedName.FindStringSubmatch(filepath.Base(r.file)); m == nil || m[1] != machine {
			continue
		}
		if len(unlisted([]revokedFile{r}, old)) > 0 {
			n++
		}
		if r.bad != nil {
			odd = append(odd, damaged(r.file, r.bad))
		}
	}
	if err := ca.signCRL(now, []*x509.RevocationList{old}); err != nil {
		return 0, nil, fmt.Errorf("%w. Nothing is revoked yet: revoke again", err)
	}
	return n, odd, nil
}

// Resigned is what signing the CRL again found and did.
type Resigned struct {
	Before  int // the CRLs that were in crl.pem: more than one after a conflict in git, and none if it was lost
	LeftOut int // the certificates in revoked/ that none of those revoked
	Revokes int // all that the new one revokes
}

// SignCRL signs the CRL again, with all that is in revoked/ and all that is in crl.pem, also on both sides of a conflict in
// git: a revocation may be on one side alone, if its file was left out of a commit.
func (ca *CA) SignCRL(now time.Time) (*Resigned, error) {
	unlock, err := ca.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	old, err := ca.crls()
	if err != nil {
		return nil, err
	}
	left, err := ca.revoked()
	if err != nil {
		return nil, err
	}
	for _, l := range old {
		left = unlisted(left, l)
	}
	if err := ca.signCRL(now, old); err != nil {
		return nil, err
	}
	l, err := ca.crl()
	if err != nil {
		return nil, err
	}
	return &Resigned{len(old), len(left), len(l.RevokedCertificateEntries)}, nil
}

// signCRL signs the CRL again: what the ones before it revoked, and every certificate in revoked/. It keeps when each was
// revoked, and its number only ever grows, also after a CRL was lost: no machine takes an older one.
func (ca *CA) signCRL(now time.Time, before []*x509.RevocationList) error {
	number := big.NewInt(now.Unix())
	var entries []x509.RevocationListEntry
	for _, old := range before {
		if old.Number != nil && old.Number.Cmp(number) >= 0 {
			number.Add(old.Number, big.NewInt(1))
		}
		for _, e := range old.RevokedCertificateEntries {
			if !slices.ContainsFunc(entries, func(x x509.RevocationListEntry) bool { return x.SerialNumber.Cmp(e.SerialNumber) == 0 }) {
				entries = append(entries, e)
			}
		}
	}
	all, err := ca.revoked()
	if err != nil {
		return err
	}
	for _, r := range all {
		for _, n := range r.serials {
			if !slices.ContainsFunc(entries, func(e x509.RevocationListEntry) bool { return e.SerialNumber.Cmp(n) == 0 }) {
				entries = append(entries, x509.RevocationListEntry{SerialNumber: n, RevocationTime: now.UTC()})
			}
		}
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{Number: number, ThisUpdate: now,
		NextUpdate: now.AddDate(0, 0, crlDays), RevokedCertificateEntries: entries}, ca.cert, ca.key)
	if err != nil {
		return err
	}
	return replace(filepath.Join(ca.dir, "crl.pem"), pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der}))
}

// crl reads the CA's CRL. Only SignCRL goes on with a crl.pem that isn't one CRL.
func (ca *CA) crl() (*x509.RevocationList, error) {
	all, err := ca.crls()
	switch {
	case err != nil:
		return nil, err
	case len(all) == 0:
		return nil, fmt.Errorf("there is no CRL in %[1]s. Run upkeep-ca crl %[1]s --key FILE, which signs one with all that is in "+
			"%[1]s/revoked", ca.dir)
	case len(all) > 1:
		return nil, fmt.Errorf("%[1]s/crl.pem has more than one CRL, as after a conflict in git. Leave it as it is, and run upkeep-ca crl "+
			"%[1]s --key FILE, which signs one with all that each of them revokes. One side alone may lack a revocation", ca.dir)
	}
	return all[0], nil
}

// crls reads every CRL in crl.pem: one, or more after a conflict in git. There is none if a person wrote that it is lost, or
// if the CA has signed nothing yet. Else a crl.pem that is missing, or that isn't whole, is an error: a revocation may be
// nowhere else.
func (ca *CA) crls() ([]*x509.RevocationList, error) {
	path := filepath.Join(ca.dir, "crl.pem")
	repair := fmt.Sprintf("Take the newest whole one from git, or from the Upkeep server, where it is tls.crl: it may have a revocation that "+
		"is nowhere else. If it is gone for good: echo %[1]s >%[2]s, and then run upkeep-ca crl %[3]s --key FILE, which signs one with all "+
		"that is in %[3]s/revoked", lost, path, ca.dir)
	data, err := readFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if unused, err := ca.unused(); err != nil || unused {
			return nil, err
		}
		return nil, fmt.Errorf("%s isn't there. %s", path, repair)
	}
	if err != nil {
		return nil, err
	}
	if string(bytes.TrimSpace(data)) == lost {
		return nil, nil
	}
	var all []*x509.RevocationList
	for _, side := range sides(data) {
		n := 0
		for b, rest := pem.Decode(side); b != nil; b, rest = pem.Decode(rest) {
			l, err := x509.ParseRevocationList(b.Bytes)
			if b.Type != "X509 CRL" || err != nil || l.CheckSignatureFrom(ca.cert) != nil {
				return nil, fmt.Errorf("%s has something else than this CA's CRL. %s", path, repair)
			}
			all = append(all, l)
			n++
		}
		if n == 0 || n != bytes.Count(side, []byte("-----BEGIN")) { // Decode passes over one that is damaged
			return nil, fmt.Errorf("%s is damaged. %s", path, repair)
		}
	}
	return all, nil
}

// sides are the file as each side of a conflict in git had it, or the file itself if it has no conflict. Git leaves the
// lines that are the same on both sides outside its marks. What both had before, which some settings show too, is in both.
func sides(data []byte) [][]byte {
	const ours, before, theirs, end = "<<<<<<<", "|||||||", "=======", ">>>>>>>"
	var one, two []byte
	in := ""
	for line := range bytes.Lines(data) {
		switch mark := string(line[:min(len(line), len(ours))]); mark {
		case ours, before, theirs, end:
			in = mark
			continue
		}
		if in != before && in != theirs {
			one = append(one, line...)
		}
		if in != before && in != ours {
			two = append(two, line...)
		}
	}
	if in == "" {
		return [][]byte{data}
	}
	return [][]byte{one, two}
}

// unused says whether the CA has signed and revoked nothing yet, by what is in its directory.
func (ca *CA) unused() (bool, error) {
	revoked, err := ca.revokedFiles()
	if err != nil || len(revoked) > 0 {
		return false, err
	}
	if err := ca.plainDir("issued"); err != nil {
		return false, err
	}
	issued, err := os.ReadDir(filepath.Join(ca.dir, "issued"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return !slices.ContainsFunc(issued, func(e fs.DirEntry) bool { return !strings.HasPrefix(e.Name(), ".") }), nil
}

// lockWait is how long one upkeep-ca waits for another. Tests change it.
var lockWait = 30 * time.Second

// lock keeps every other upkeep-ca on this machine out of the directory until unlock: else one could sign for a machine
// while another revokes it, and leave it a certificate that is good. The directory itself is locked, so that git sees no
// new file, and the lock ends with the program.
func (ca *CA) lock() (unlock func(), err error) {
	d, err := os.Open(ca.dir)
	if err != nil {
		return nil, err
	}
	for until := time.Now().Add(lockWait); ; time.Sleep(20 * time.Millisecond) {
		err = syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return func() { d.Close() }, nil
		case errors.Is(err, syscall.EINTR), errors.Is(err, syscall.EWOULDBLOCK) && time.Now().Before(until):
			continue
		}
		d.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another upkeep-ca, or whatever else has locked %s, didn't end within %s. Try again once it has", ca.dir, lockWait)
		}
		return nil, fmt.Errorf("%s can't be locked, so that no two upkeep-ca change it at once: %w. Use a copy of it on a disk of this machine", ca.dir, err)
	}
}

// readFile reads a file in the CA's directory, never through a link, and refuses one that is too long for a
// certificate or a CRL.
func readFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s is a link, and the CA's directory holds none", path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s isn't a file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, identity.MaxFile+1))
	if err == nil && len(data) > identity.MaxFile {
		err = fmt.Errorf("%s is longer than %d KiB", path, identity.MaxFile>>10)
	}
	return data, err
}

// plainDir checks a directory in the CA's directory, if it is there: a directory, and no link.
func (ca *CA) plainDir(name string) error {
	path := filepath.Join(ca.dir, name)
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !fi.IsDir():
		return fmt.Errorf("%s isn't a directory: the CA's directory holds no links", path)
	}
	return nil
}

// makeDir makes directories in the CA's directory that aren't there yet, in order, after checking each.
func (ca *CA) makeDir(names ...string) error {
	for _, n := range names {
		if err := ca.plainDir(n); err != nil {
			return err
		}
		if err := os.Mkdir(filepath.Join(ca.dir, n), 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// replace writes a file whole, through a new file renamed in its place.
func replace(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := writeNew(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// outside refuses a key file in the CA's directory, which is kept in git: the key would be too.
func outside(keyFile, dir string) error {
	realDir, err := realPath(dir)
	if err != nil {
		return err
	}
	realKey, err := realPath(keyFile)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(realDir, realKey); err != nil || rel != ".." && !strings.HasPrefix(rel, "../") {
		return fmt.Errorf("%s is in %s, which isn't secret and is kept in git: keep the CA's key elsewhere", keyFile, dir)
	}
	return nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err)
	}
	return n.Add(n, big.NewInt(1))
}

// realPath is path with no links in it, as far as it is there yet.
func realPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	rest := ""
	for {
		real, err := filepath.EvalSymlinks(path)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || path == filepath.Dir(path) {
			return "", err
		}
		path, rest = filepath.Dir(path), filepath.Join(filepath.Base(path), rest)
	}
}

// writeNew writes a file that isn't there yet, nor a link in its place, and syncs it.
func writeNew(path string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

// printable is what of a machine's text can be shown: it may be anything.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || r > '~' {
			return '?'
		}
		return r
	}, s)
	return s[:min(len(s), 200)]
}
