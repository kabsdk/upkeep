// Package identity knows who somebody is by the certificates of Upkeep's own CA, and nothing else (decisions 15, 19
// and 32).
//
// Each certificate is for one machine, under its full name, and good for one thing: see Use. Whoever breaks into the
// part of an agent that talks to the network, and has the key of its connection, can't sign a lease message with it.
package identity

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
	"math/big"
	"slices"
	"time"
)

// Use is the one thing that a certificate is good for.
type Use int

// What certificates are good for.
const (
	Connection    Use = iota // an agent's connection to the Upkeep server
	LeaseMessages            // the messages with which an agent tells the rest of its group about the lease
	Server                   // the Upkeep server's end of the connection
)

func (u Use) String() string {
	switch u {
	case Connection:
		return "the connection to the Upkeep server"
	case LeaseMessages:
		return "lease messages"
	case Server:
		return "the Upkeep server"
	}
	return fmt.Sprintf("use %d", int(u))
}

// documentSigning is the extended key usage of what isn't the end of a TLS connection and signs something that has a
// meaning (RFC 9336). No program takes such a certificate for a client or a server.
var documentSigning = asn1.ObjectIdentifier{1, 3, 6, 1, 5, 5, 7, 3, 36}

// Is says whether a certificate is good for u, and for nothing else. It doesn't say whether the CA signed it.
func (u Use) Is(c *x509.Certificate) bool {
	switch u {
	case Connection:
		return len(c.UnknownExtKeyUsage) == 0 && slices.Equal(c.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	case LeaseMessages:
		return len(c.ExtKeyUsage) == 0 && len(c.UnknownExtKeyUsage) == 1 && c.UnknownExtKeyUsage[0].Equal(documentSigning)
	case Server:
		return len(c.UnknownExtKeyUsage) == 0 && slices.Equal(c.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	}
	return false
}

// MaxFile is how long a file with certificates or a CRL may be.
const MaxFile = 1 << 20

const maxCAs = 8

// CA is who Upkeep trusts to say who somebody is. While the CA is being replaced, that is two of them.
type CA struct{ all []*authority }

type authority struct {
	cert *x509.Certificate
	crl  *x509.RevocationList // what it has revoked; nil if it hasn't said
}

// ReadCA reads the file with the CA's certificate.
func ReadCA(data []byte) (*CA, error) {
	blocks, err := blocks(data, "CERTIFICATE")
	if err != nil {
		return nil, err
	}
	if len(blocks) > maxCAs {
		return nil, fmt.Errorf("%d certificates; at most %d", len(blocks), maxCAs)
	}
	ca := new(CA)
	for _, b := range blocks {
		c, err := x509.ParseCertificate(b)
		if err != nil {
			return nil, err
		}
		if !c.BasicConstraintsValid || !c.IsCA || c.KeyUsage&x509.KeyUsageCertSign == 0 || c.KeyUsage&x509.KeyUsageCRLSign == 0 {
			return nil, fmt.Errorf("%s isn't a CA that may sign certificates and CRLs", name(c))
		}
		if slices.ContainsFunc(ca.all, func(a *authority) bool { return a.cert.Equal(c) }) {
			return nil, fmt.Errorf("%s is there twice", name(c))
		}
		ca.all = append(ca.all, &authority{cert: c})
	}
	return ca, nil
}

// ReadCRL reads the file with what each CA has revoked. A CRL that none of them has signed is refused.
func (ca *CA) ReadCRL(data []byte) error {
	blocks, err := blocks(data, "X509 CRL")
	if err != nil {
		return err
	}
	lists := make(map[*authority]*x509.RevocationList)
	for _, b := range blocks {
		l, err := x509.ParseRevocationList(b)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(ca.all, func(a *authority) bool { return l.CheckSignatureFrom(a.cert) == nil })
		if i < 0 {
			return errors.New("a CRL that the CA didn't sign")
		}
		if lists[ca.all[i]] != nil {
			return fmt.Errorf("two CRLs of %s", name(ca.all[i].cert))
		}
		lists[ca.all[i]] = l
	}
	for _, a := range ca.all {
		a.crl = lists[a]
	}
	return nil
}

// TimeError says that a certificate isn't good at the moment, though there is nothing else wrong with it.
type TimeError struct{ msg string }

func (e *TimeError) Error() string { return e.msg }

// RevokedError says that the CA has revoked a certificate.
type RevokedError struct{ msg string }

func (e *RevokedError) Error() string { return e.msg }

// Check says why c isn't the certificate of that machine for that use, or nil if it is.
func (ca *CA) Check(c *x509.Certificate, machine string, use Use, now time.Time) error {
	i := slices.IndexFunc(ca.all, func(a *authority) bool { return c.CheckSignatureFrom(a.cert) == nil })
	if i < 0 {
		return errors.New("the CA didn't sign it")
	}
	a := ca.all[i]
	switch {
	case c.IsCA:
		return errors.New("it is a CA's")
	case !slices.Equal(c.DNSNames, []string{machine}) || len(c.IPAddresses)+len(c.URIs)+len(c.EmailAddresses) > 0:
		return fmt.Errorf("it is for %q, and not for %q alone", c.DNSNames, machine) // who sent it says machine: show it as text
	case !use.Is(c):
		return fmt.Errorf("it isn't for %s alone", use)
	}
	// The same once more, as everybody else who uses certificates does it. It also looks at the times, which is done below.
	roots := x509.NewCertPool()
	roots.AddCert(a.cert)
	at := c.NotBefore
	if at.Before(a.cert.NotBefore) {
		at = a.cert.NotBefore
	}
	if _, err := c.Verify(x509.VerifyOptions{Roots: roots, DNSName: machine, CurrentTime: at,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return err
	}
	if a.revokes(c.SerialNumber) {
		return &RevokedError{"it is revoked"}
	}
	for _, x := range []struct {
		whose string
		c     *x509.Certificate
	}{{"it", c}, {"the CA's certificate", a.cert}} {
		if now.Before(x.c.NotBefore) {
			return &TimeError{fmt.Sprintf("%s isn't valid before %s, and this machine's clock says %s", x.whose, date(x.c.NotBefore), date(now))}
		}
		if now.After(x.c.NotAfter) {
			return &TimeError{fmt.Sprintf("%s expired on %s, and this machine's clock says %s", x.whose, date(x.c.NotAfter), date(now))}
		}
	}
	return nil
}

// CheckRevoked says that the CA has revoked c, or why nobody can say whether it has, or nil if it hasn't. It looks at
// nothing else, for a program that checks the rest as any TLS client does.
func (ca *CA) CheckRevoked(c *x509.Certificate) error {
	i := slices.IndexFunc(ca.all, func(a *authority) bool { return c.CheckSignatureFrom(a.cert) == nil })
	if i < 0 {
		return errors.New("the CA didn't sign it")
	}
	if err := ca.SaysWhatItRevoked(c); err != nil {
		return err
	}
	if ca.all[i].revokes(c.SerialNumber) {
		return &RevokedError{"it is revoked"}
	}
	return nil
}

// WithoutCRL names each CA whose CRL isn't there, as when a second CA was added to the one file and forgotten in the
// other. No certificate of it is taken where it matters whether it was revoked.
func (ca *CA) WithoutCRL() []string {
	var names []string
	for _, a := range ca.all {
		if a.crl == nil {
			names = append(names, name(a.cert))
		}
	}
	return names
}

// SaysWhatItRevoked says why the CA that signed c can't be asked whether it has revoked it, or nil if it can.
func (ca *CA) SaysWhatItRevoked(c *x509.Certificate) error {
	for _, a := range ca.all {
		if c.CheckSignatureFrom(a.cert) == nil && a.crl == nil {
			return fmt.Errorf("there is no CRL of %s", name(a.cert))
		}
	}
	return nil
}

// Until is when the last of the CAs' certificates expires.
func (ca *CA) Until() time.Time {
	var t time.Time
	for _, a := range ca.all {
		if a.cert.NotAfter.After(t) {
			t = a.cert.NotAfter
		}
	}
	return t
}

// Revoked is how many certificates the CAs have revoked.
func (ca *CA) Revoked() int {
	n := 0
	for _, a := range ca.all {
		n += len(a.revoked())
	}
	return n
}

func (a *authority) revokes(serial *big.Int) bool {
	return slices.ContainsFunc(a.revoked(), func(r x509.RevocationListEntry) bool { return r.SerialNumber.Cmp(serial) == 0 })
}

func (a *authority) revoked() []x509.RevocationListEntry {
	if a.crl == nil {
		return nil
	}
	return a.crl.RevokedCertificateEntries
}

// ReadCertificate reads a file with one certificate.
func ReadCertificate(data []byte) (*x509.Certificate, error) {
	blocks, err := blocks(data, "CERTIFICATE")
	if err != nil {
		return nil, err
	}
	if len(blocks) != 1 {
		return nil, fmt.Errorf("%d certificates; it should be one", len(blocks))
	}
	return x509.ParseCertificate(blocks[0])
}

// blocks are the parts of a PEM file that has only parts of that kind. Text around them is skipped, as everywhere.
func blocks(data []byte, kind string) ([][]byte, error) {
	if len(data) > MaxFile {
		return nil, fmt.Errorf("longer than %d KiB", MaxFile>>10)
	}
	var all [][]byte
	for {
		b, rest := pem.Decode(data)
		if b == nil {
			break
		}
		if b.Type != kind {
			return nil, fmt.Errorf("it has a %q, and should only have a %q", b.Type, kind)
		}
		all, data = append(all, b.Bytes), rest
	}
	if len(all) == 0 || bytes.Contains(data, []byte("-----BEGIN")) {
		return nil, fmt.Errorf("it isn't a PEM file with a %q", kind)
	}
	return all, nil
}

// Key reads a machine's key.
func Key(data []byte) (*ecdsa.PrivateKey, error) {
	b, rest := pem.Decode(data)
	if b == nil || len(bytes.TrimSpace(rest)) > 0 || b.Type != "PRIVATE KEY" && b.Type != "EC PRIVATE KEY" {
		return nil, errors.New("it isn't a PEM file with one private key") // never what is in it
	}
	var key any
	var err error
	if b.Type == "EC PRIVATE KEY" {
		key, err = x509.ParseECPrivateKey(b.Bytes)
	} else {
		key, err = x509.ParsePKCS8PrivateKey(b.Bytes)
	}
	if err != nil {
		return nil, errors.New("the private key in it is damaged")
	}
	k, ok := key.(*ecdsa.PrivateKey)
	if !ok || k.Curve != elliptic.P256() {
		return nil, errors.New("the private key in it isn't an ECDSA key on the curve P-256")
	}
	return k, nil
}

func name(c *x509.Certificate) string {
	if s := c.Subject.String(); s != "" {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf("the certificate %x", c.SerialNumber)
}

func date(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }

// NewKey makes a key for a machine, as it is in its file.
func NewKey() ([]byte, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// Request asks the CA for a certificate of that machine for that use. Whoever signs it has to look that it asks for nothing
// else: it comes from a machine that may be in somebody else's hands.
func Request(key *ecdsa.PrivateKey, machine string, use Use) ([]byte, error) {
	oid, ok := usages[use]
	if !ok {
		return nil, fmt.Errorf("nothing asks for a certificate for %s", use)
	}
	usage, err := asn1.Marshal([]asn1.ObjectIdentifier{oid})
	if err != nil {
		return nil, err
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: short(machine)}, DNSNames: []string{machine},
		ExtraExtensions: []pkix.Extension{
			{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Critical: true, Value: []byte{0x30, 0}},                // basic constraints: no CA
			{Id: asn1.ObjectIdentifier{2, 5, 29, 15}, Critical: true, Value: []byte{0x03, 0x02, 0x07, 0x80}}, // key usage: digital signature
			{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Value: usage},
		}}, key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// usages are the extended key usages of each use.
var usages = map[Use]asn1.ObjectIdentifier{
	Connection:    {1, 3, 6, 1, 5, 5, 7, 3, 2},
	LeaseMessages: documentSigning,
	Server:        {1, 3, 6, 1, 5, 5, 7, 3, 1},
}

// short is a name that fits in a certificate's subject, where 64 characters are the most. Nobody reads it there but people:
// the name that counts is the DNS name.
func short(machine string) string { return machine[:min(64, len(machine))] }
