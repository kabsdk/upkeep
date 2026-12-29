package keys

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"time"
)

// Go's TLS has no way to send a bare key, so each one is in a certificate that it signed itself. Upkeep's programs look at the key and
// at nothing else in it. Other programs trust the server by that certificate as a file, so it has to be the same, byte for byte, each
// time that it is made, and with every version of Upkeep and of Go (decision 81).
var (
	certFrom = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)      // for a machine whose clock is wrong
	certTo   = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC) // it has no end (RFC 5280, 4.1.2.5)
)

// Certificate is the one for programs of Upkeep's.
func (k *Key) Certificate() (tls.Certificate, error) { return k.certificate(k.Main) }

// OtherCertificate is the server's for the programs of others that cannot check the first.
func (k *Key) OtherCertificate() (tls.Certificate, error) { return k.certificate(k.Other) }

// PEM is the server's two certificates as one file, which a program of others trusts the server by.
func (k *Key) PEM() ([]byte, error) {
	var out bytes.Buffer
	for _, certificate := range []func() (tls.Certificate, error){k.Certificate, k.OtherCertificate} {
		c, err := certificate()
		if err != nil {
			return nil, err
		}
		if err := pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: c.Certificate[0]}); err != nil {
			return nil, err
		}
	}
	return out.Bytes(), nil
}

func (k *Key) certificate(key crypto.Signer) (tls.Certificate, error) {
	h, err := Of(key.Public())
	if err != nil {
		return tls.Certificate{}, err
	}
	use := x509.ExtKeyUsageClientAuth
	if k.Kind == Server {
		use = x509.ExtKeyUsageServerAuth
	}
	serial := new(big.Int).SetBytes(h[:16])
	c := &x509.Certificate{
		SerialNumber: serial.SetBit(serial, 127, 0).SetBit(serial, 126, 1), // positive, and always as long
		Subject:      pkix.Name{CommonName: k.Name[:min(64, len(k.Name))]}, // more is not allowed there; the name that counts is the next one
		DNSNames:     []string{k.Name},
		NotBefore:    certFrom, NotAfter: certTo,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{use},
		BasicConstraintsValid: true, // it is no CA
		// The server's two certificates have one name. By these a program finds which of them signed which.
		SubjectKeyId: h[:20], AuthorityKeyId: h[:20],
	}
	der, err := x509.CreateCertificate(nil, c, c, key.Public(), steady{key})
	if err != nil {
		return tls.Certificate{}, err
	}
	leaf, err := x509.ParseCertificate(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, err
}

// steady signs the same with the same bytes.
type steady struct{ crypto.Signer }

func (s steady) Sign(_ io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	if k, ok := s.Signer.(*mldsa.PrivateKey); ok {
		return k.SignDeterministic(digest, opts)
	}
	return s.Signer.Sign(nil, digest, opts) // RFC 6979, for want of anything random
}
