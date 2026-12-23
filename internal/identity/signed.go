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
	if missing := a.leavesOut(b); missing > 0 {
		return nil, fmt.Errorf("the CRL that came with them leaves out %d certificates that this machine's revokes: the CA's "+
			"folder that it came from is another copy, and would take back what was revoked. Take the one that is up to date",
			missing)
	}
	return all, nil
}

// Had is what a machine had that has lost its CA's certificate, and still has the CRL: the CA that came with s, with that
// CRL. So Trust compares the two also then.
func (s *Signed) Had(crl []byte) (*CA, error) {
	ca, err := ReadCA([]byte(s.CA))
	if err != nil {
		return nil, fmt.Errorf("the CA that came with them: %v", err)
	}
	if err := ca.ReadCRL(crl); err != nil {
		return nil, err
	}
	return ca, nil
}

// TakesBack says why ca mustn't take the place of had, or nil if it may: the CRL of a CA that both have is older, or
// gone, or leaves out what the one before it revokes.
func (ca *CA) TakesBack(had *CA) error {
	for _, a := range ca.all {
		i := slices.IndexFunc(had.all, func(b *authority) bool { return b.cert.Equal(a.cert) })
		if i < 0 || had.all[i].crl == nil {
			continue
		}
		b := had.all[i]
		switch {
		case a.crl == nil:
			return fmt.Errorf("the CRL of %s is gone", name(a.cert))
		case number(a.crl).Cmp(number(b.crl)) < 0:
			return fmt.Errorf("the CRL of %s has number %v, and is older than the one before it, number %v", name(a.cert), number(a.crl), number(b.crl))
		case a.leavesOut(b) > 0:
			return fmt.Errorf("the CRL of %s leaves out %d certificates that the one before it revokes", name(a.cert), a.leavesOut(b))
		}
	}
	return nil
}

// Newest is ca once it has taken the place of what was seen before it, and with it each CA that ca no longer has: what
// TakesBack compares the next one with, so that a CA that comes back does so with no older CRL. It is no CA to trust.
func (ca *CA) Newest(seen *CA) *CA {
	all := slices.Clone(ca.all)
	for _, b := range seen.all {
		if !slices.ContainsFunc(ca.all, func(a *authority) bool { return a.cert.Equal(b.cert) }) {
			all = append(all, b)
		}
	}
	return &CA{all: all}
}

// leavesOut is how many certificates b revokes and a doesn't.
func (a *authority) leavesOut(b *authority) int {
	n := 0
	for _, e := range b.revoked() {
		if !a.revokes(e.SerialNumber) {
			n++
		}
	}
	return n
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
