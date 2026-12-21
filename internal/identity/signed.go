package identity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"time"
)

// Signed is what upkeep-ca sign prints for a machine, and the machine's certificates --install reads: the CA, what it
// has revoked, and the certificates that it signed, each for one use. Without certificates it still brings the CRL.
type Signed struct {
	CA           string        `json:"ca"`
	CRL          string        `json:"crl"`
	Certificates []Certificate `json:"certificates"`
}

// Certificate is one that the CA signed for a machine, for one use.
type Certificate struct {
	Use         string `json:"use"` // connection, lease or server
	Certificate string `json:"certificate"`
}

// ReadSigned reads what upkeep-ca sign printed, and nothing else: one certificate for each use at most.
func ReadSigned(r io.Reader) (*Signed, error) {
	data, err := io.ReadAll(io.LimitReader(r, 3*MaxFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 3*MaxFile {
		return nil, fmt.Errorf("longer than %d KiB", 3*MaxFile>>10)
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	var s *Signed
	if err := d.Decode(&s); err != nil {
		return nil, fmt.Errorf("it isn't what upkeep-ca sign prints: %v", err)
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("it isn't what upkeep-ca sign prints: there is more after its end")
	}
	if s == nil || s.CA == "" || s.CRL == "" || s.Certificates == nil {
		return nil, errors.New("it isn't what upkeep-ca sign prints: the CA, the CRL or the list of certificates is missing")
	}
	seen := map[string]bool{}
	for _, c := range s.Certificates {
		if seen[c.Use] {
			return nil, fmt.Errorf("it has two certificates for %q", c.Use)
		}
		seen[c.Use] = true
	}
	return s, nil
}

// Trust reads the CA and the CRL that came with s, to check its certificates with, once it has checked them against
// had: the CA that the machine has, with its CRL, or nil if it has none. upkeep-ca gives one CA, which must be one that
// the machine has, and its CRL must revoke all that the machine's does, and be no older: else the CA's folder that they
// came from is another, or old, and would take back what was revoked. Another CA that the machine has too stays: while the
// CA is being replaced, certificates of both are in use.
func (s *Signed) Trust(had *CA) (*CA, error) {
	ca, err := ReadCA([]byte(s.CA))
	if err != nil {
		return nil, fmt.Errorf("the CA that came with them: %v", err)
	}
	if len(ca.all) != 1 {
		return nil, fmt.Errorf("%d CAs came with them, and upkeep-ca gives one", len(ca.all))
	}
	if err := ca.ReadCRL([]byte(s.CRL)); err != nil {
		return nil, fmt.Errorf("the CRL that came with them: %v", err)
	}
	a := ca.all[0]
	if a.crl == nil {
		return nil, errors.New("no CRL of the CA came with them")
	}
	if had == nil {
		return ca, nil
	}
	i := slices.IndexFunc(had.all, func(b *authority) bool { return b.cert.Equal(a.cert) })
	if i < 0 {
		return nil, errors.New("the CA that came with them isn't the one this machine has: the CA's folder that it came " +
			"from is another. If the CA is being replaced, put the new one's certificate and CRL in this machine's files too, below the old ones")
	}
	b, all := had.all[i], &CA{slices.Clone(had.all)}
	all.all[i] = a
	if b.crl == nil {
		return all, nil
	}
	if number(a.crl).Cmp(number(b.crl)) < 0 {
		return nil, fmt.Errorf("the CRL that came with them is older than the one this machine has, number %v: the CA's "+
			"folder that it came from is old, and would take back what was revoked since. Take the one that is up to date",
			number(b.crl))
	}
	missing := 0
	for _, e := range b.crl.RevokedCertificateEntries {
		if !slices.ContainsFunc(a.crl.RevokedCertificateEntries, func(n x509.RevocationListEntry) bool {
			return n.SerialNumber.Cmp(e.SerialNumber) == 0
		}) {
			missing++
		}
	}
	if missing > 0 {
		return nil, fmt.Errorf("the CRL that came with them leaves out %d certificates that this machine's revokes: the CA's "+
			"folder that it came from is another copy, and would take back what was revoked. Take the one that is up to date",
			missing)
	}
	return all, nil
}

// Files are the CA's certificates and CRLs, as their files have them, with nothing around them.
func (ca *CA) Files() (certs, crls []byte) {
	for _, a := range ca.all {
		certs = append(certs, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.cert.Raw})...)
		if a.crl != nil {
			crls = append(crls, pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: a.crl.Raw})...)
		}
	}
	return certs, crls
}

// number is a CRL's number, or 0 if it has none.
func number(l *x509.RevocationList) *big.Int {
	if l.Number == nil {
		return new(big.Int)
	}
	return l.Number
}

// Installable checks a certificate that the CA signed for a machine, against the machine's own key for that use, and
// returns it as the file for it has it, with nothing around it. A certificate in the wrong file, or for another key,
// would leave the machine without one that works.
func (ca *CA) Installable(c Certificate, machine string, use Use, key *ecdsa.PrivateKey, now time.Time) ([]byte, error) {
	cert, err := ReadCertificate([]byte(c.Certificate))
	switch {
	case err != nil:
		return nil, err
	case key == nil:
		return nil, errors.New("this machine has no key for it")
	case !key.PublicKey.Equal(cert.PublicKey):
		return nil, errors.New("it is for another key than this machine's")
	}
	if err := ca.Check(cert, machine, use, now); err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), nil
}
