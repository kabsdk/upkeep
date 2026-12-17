package agentconfig

import (
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"
	"time"

	"github.com/kabsdk/upkeep/internal/identity"
)

// Identity is what the files under tls say: who this machine is, and who says who the others are. A file that isn't there,
// or can't be used, doesn't stop the agent: it runs the jobs that root starts, and doesn't connect to the Upkeep server.
type Identity struct {
	CA         *identity.CA // nil if it can't be used
	Connection Credential
	Lease      Credential
}

// Credential is one of the machine's certificates, with its key.
type Credential struct {
	Use           identity.Use
	File, KeyFile string
	Cert          *x509.Certificate // nil if it can't be read
	Key           *ecdsa.PrivateKey // nil if it can't be read
	// Why it can't be used now, or nil if it can.
	Why error
}

// warnBefore is how long before a certificate expires somebody should know that nobody has renewed it.
const warnBefore = 30 * 24 * time.Hour

// Identity reads them.
func (c *Config) Identity(f Files) Identity { return c.identity(f, new(Report)) }

func (c *Config) identity(f Files, to *Report) Identity {
	const until = "the agent won't connect to the Upkeep server until "
	now, r, missing := f.now(), new(Report), 0
	defer func() {
		if missing == 6 { // a machine that nobody has given any yet
			r.Warnings = nil
			r.warn("tls", "there are no certificates yet, such as %s; "+until+"there are", c.TLS.Cert)
		}
		to.Problems, to.Warnings = append(to.Problems, r.Problems...), append(to.Warnings, r.Warnings...)
	}()
	read := func(field, path string, k kind) ([]byte, error) {
		if !cleanPath(r, field, path) {
			return nil, errors.New("its path isn't good")
		}
		b, err := f.read(path, k)
		switch {
		case errors.Is(err, errNotExist):
			missing++
			r.warn(field, "%v; "+until+"it does", err)
		case err != nil:
			r.problem(field, "%v", err)
		}
		return b, err
	}
	repair := func(field, path string, err error) error {
		r.warn(field, "%s: %v; "+until+"that is repaired", path, err)
		return err
	}
	id := Identity{
		Connection: Credential{Use: identity.Connection, File: c.TLS.Cert, KeyFile: c.TLS.Key},
		Lease:      Credential{Use: identity.LeaseMessages, File: c.TLS.LeaseCert, KeyFile: c.TLS.LeaseKey},
	}
	ca, err := read("tls.ca", c.TLS.CA, readable)
	if err == nil {
		if id.CA, err = identity.ReadCA(ca); err != nil {
			repair("tls.ca", c.TLS.CA, err)
		}
	}
	if crl, err := read("tls.crl", c.TLS.CRL, readable); err == nil && id.CA != nil {
		if err := id.CA.ReadCRL(crl); err != nil {
			repair("tls.crl", c.TLS.CRL, err)
		}
	}
	for _, x := range []struct {
		*Credential
		cert, key string
	}{{&id.Connection, "tls.cert", "tls.key"}, {&id.Lease, "tls.lease_cert", "tls.lease_key"}} {
		key, err := read(x.key, x.KeyFile, private)
		if err == nil {
			if x.Key, err = identity.Key(key); err != nil {
				repair(x.key, x.KeyFile, err)
			}
		}
		x.Why = err
		cert, err := read(x.cert, x.File, readable)
		if err == nil {
			if x.Cert, err = identity.ReadCertificate(cert); err != nil {
				repair(x.cert, x.File, err)
			}
		}
		switch {
		case err != nil:
		case id.CA == nil:
			err = errors.New("there is no CA to check it")
		case x.Key != nil && !x.Key.PublicKey.Equal(x.Cert.PublicKey):
			err = repair(x.cert, x.File, fmt.Errorf("it is for another key than the one in %s", x.KeyFile))
		default:
			if err = id.CA.Check(x.Cert, c.AgentName, x.Use, now); err != nil {
				repair(x.cert, x.File, err)
			} else if x.Cert.NotAfter.Before(now.Add(warnBefore)) {
				r.warn(x.cert, "%s: it expires on %s, and nobody has renewed it", x.File, x.Cert.NotAfter.Local().Format(time.DateOnly))
			}
		}
		if x.Why == nil {
			x.Why = err
		}
	}
	return id
}
