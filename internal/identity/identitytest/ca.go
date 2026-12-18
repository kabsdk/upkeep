// Package identitytest is a CA for tests. What goes wrong in it panics.
package identitytest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"time"
)

// CA signs certificates as the one of a real Upkeep does.
type CA struct {
	Cert *x509.Certificate
	Key  *ecdsa.PrivateKey
	crls int64
}

// Now is when the certificates that a CA makes begin to be valid, less an hour.
var Now = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

// New makes a CA that is valid for ten years.
func New(name string) *CA {
	ca := &CA{Key: Key()}
	c := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: name}, NotBefore: Now.Add(-time.Hour), NotAfter: Now.AddDate(10, 0, 0),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	ca.Cert = ca.sign(c, c, &ca.Key.PublicKey)
	return ca
}

// Key makes a machine's key.
func Key() *ecdsa.PrivateKey { return must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader)) }

// Issue signs a certificate for a year, after change has changed what would be in it.
func (ca *CA) Issue(machine string, key *ecdsa.PublicKey, change ...func(*x509.Certificate)) *x509.Certificate {
	c := &x509.Certificate{SerialNumber: serial(), Subject: pkix.Name{CommonName: machine}, DNSNames: []string{machine}, NotBefore: Now.Add(-time.Hour),
		NotAfter: Now.AddDate(1, 0, 0), BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature}
	for _, f := range change {
		f(c)
	}
	return ca.sign(c, ca.Cert, key)
}

// ForClient, ForServer and ForLeases are the changes that make a certificate good for that.
func ForClient(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }

// ForServer is for the Upkeep server.
func ForServer(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }

// ForLeases is for lease messages.
func ForLeases(c *x509.Certificate) {
	c.UnknownExtKeyUsage = []asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 36}}
}

func (ca *CA) sign(c, parent *x509.Certificate, key *ecdsa.PublicKey) *x509.Certificate {
	return must(x509.ParseCertificate(must(x509.CreateCertificate(rand.Reader, c, parent, key, ca.Key))))
}

// Revoke makes a CRL with these certificates.
func (ca *CA) Revoke(all ...*x509.Certificate) []byte {
	ca.crls++
	l := &x509.RevocationList{Number: big.NewInt(ca.crls), ThisUpdate: Now, NextUpdate: Now.AddDate(10, 0, 0)}
	for _, c := range all {
		l.RevokedCertificateEntries = append(l.RevokedCertificateEntries, x509.RevocationListEntry{SerialNumber: c.SerialNumber, RevocationTime: Now})
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: must(x509.CreateRevocationList(rand.Reader, l, ca.Cert, ca.Key))})
}

// PEM is certificates as they are in a file.
func PEM(all ...*x509.Certificate) []byte {
	var b []byte
	for _, c := range all {
		b = append(b, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return b
}

// KeyPEM is a key as it is in a file.
func KeyPEM(k *ecdsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: must(x509.MarshalPKCS8PrivateKey(k))})
}

func serial() *big.Int { return must(rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))) }

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
