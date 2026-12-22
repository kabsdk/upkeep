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
// or can't be used, doesn't stop the agent: it runs the jobs that root starts, and doesn't connect to the Upkeep server, or
// its group gets no lease.
type Identity struct {
	CA *identity.CA // nil if it can't be used
	// The files as they were read, or nil if they couldn't be. The agent gives the connection's to upkeep-connect, and
	// tells by them whether a file has changed since.
	CAFile, CRLFile []byte
	// Why the CA, or the list of what it has revoked, can't be used now, or nil if it can. Without that list the agent
	// takes no lease messages.
	CAWhy, CRLWhy error
	Connection    Credential
	Lease         Credential
}

// ErrSharedKey says that the key for lease messages is the connection's too. Then whoever breaks into the part of the
// agent that connects could sign lease messages, which two keys are there to prevent.
var ErrSharedKey = errors.New("it is the connection's key too, and each use needs a key of its own")

// Credential is one of the machine's certificates, with its key.
type Credential struct {
	Use           identity.Use
	File, KeyFile string
	Cert          *x509.Certificate // nil if it can't be read
	Key           *ecdsa.PrivateKey // nil if it can't be read
	// What the files had, or nil if they couldn't be read.
	CertData, KeyData []byte
	// Why it can't be used now, or nil if it can.
	Why error
}

// WarnBefore is how long before a certificate expires check-config warns that nobody has renewed it.
const WarnBefore = 30 * 24 * time.Hour

// Identity reads them.
func (c *Config) Identity(f Files) Identity { return c.identity(f, new(Report)) }

func (c *Config) identity(f Files, to *Report) Identity {
	now, r, missing := f.now(), new(Report), 0
	// What it means while the file of that field is missing or can't be used.
	group, lease := "", " once it is in a group" // alone, it has no other member to talk to
	if c.Group != nil {
		group = ", and its group gets no lease"
		lease = group
	}
	meaning := map[string]string{
		"tls.ca":         "the agent won't connect to the Upkeep server, nor take lease messages" + lease,
		"tls.crl":        "the agent takes no lease messages" + lease,
		"tls.cert":       "the agent won't connect to the Upkeep server",
		"tls.key":        "the agent won't connect to the Upkeep server",
		"tls.lease_cert": "the other members take no lease messages from this one" + lease,
		"tls.lease_key":  "the other members take no lease messages from this one" + lease,
	}
	defer func() {
		if missing == 6 { // a machine that nobody has given any yet
			r.Warnings = nil
			r.warn("tls", "there are no certificates yet, such as %s; until there are, the agent won't connect to the Upkeep server%s",
				c.TLS.Cert, group)
		}
		to.Problems, to.Warnings = append(to.Problems, r.Problems...), append(to.Warnings, r.Warnings...)
	}()
	read := func(field, path string, k kind) ([]byte, error) {
		if !cleanPath(r, field, path) {
			return nil, errors.New("its path isn't good")
		}
		b, err := f.read(path, k)
		if err != nil {
			b = nil
		}
		switch {
		case errors.Is(err, errNotExist):
			missing++
			r.warn(field, "%v; until it does, %s", err, meaning[field])
		case err != nil:
			r.problem(field, "%v", err)
		}
		return b, err
	}
	repair := func(field, path string, err error) error {
		r.warn(field, "%s: %v; until that is repaired, %s", path, err, meaning[field])
		return err
	}
	id := Identity{
		Connection: Credential{Use: identity.Connection, File: c.TLS.Cert, KeyFile: c.TLS.Key},
		Lease:      Credential{Use: identity.LeaseMessages, File: c.TLS.LeaseCert, KeyFile: c.TLS.LeaseKey},
	}
	ca, err := read("tls.ca", c.TLS.CA, readable)
	id.CAFile = ca
	if err == nil {
		if id.CA, err = identity.ReadCA(ca); err != nil {
			repair("tls.ca", c.TLS.CA, err)
		}
	}
	id.CAWhy = err
	crl, err := read("tls.crl", c.TLS.CRL, readable)
	id.CRLFile = crl
	switch {
	case err != nil:
	case id.CA == nil:
		err = errors.New("there is no CA to check it")
	default:
		if err = id.CA.ReadCRL(crl); err != nil {
			repair("tls.crl", c.TLS.CRL, err)
			break
		}
		for _, name := range id.CA.WithoutCRL() { // as while the CA is replaced
			r.warn("tls.crl", "%s has no CRL of %s, which is in %s; until it has, the agent takes no server and no lease message with a "+
				"certificate of that CA%s", c.TLS.CRL, name, c.TLS.CA, group)
		}
	}
	id.CRLWhy = err
	if c.TLS.Key == c.TLS.LeaseKey {
		r.problem("tls.lease_key", "it is tls.key's file too; each use needs a key of its own, so that whoever has the connection's "+
			"key can't sign lease messages. Give it another file, such as /etc/upkeep/tls/lease.key")
	}
	// certificates --install would write one over the other, such as a certificate over a key.
	files := map[string]string{}
	for _, x := range [][2]string{{"tls.ca", c.TLS.CA}, {"tls.crl", c.TLS.CRL}, {"tls.cert", c.TLS.Cert}, {"tls.key", c.TLS.Key},
		{"tls.lease_cert", c.TLS.LeaseCert}, {"tls.lease_key", c.TLS.LeaseKey}} {
		if other, ok := files[x[1]]; ok && !(other == "tls.key" && x[0] == "tls.lease_key") {
			r.problem(x[0], "it is %s's file too; each needs a file of its own", other)
		}
		files[x[1]] = x[0]
	}
	for _, x := range []struct {
		*Credential
		cert, key string
	}{{&id.Connection, "tls.cert", "tls.key"}, {&id.Lease, "tls.lease_cert", "tls.lease_key"}} {
		key, err := read(x.key, x.KeyFile, private)
		x.KeyData = key
		if err == nil {
			if x.Key, err = identity.Key(key); err != nil {
				repair(x.key, x.KeyFile, err)
			}
		}
		x.Why = err
		// Before the certificate: else a machine would ask for one for this key.
		if x.Use == identity.LeaseMessages && x.Key != nil && id.Connection.Key != nil && x.Key.Equal(id.Connection.Key) {
			if x.KeyFile != id.Connection.KeyFile { // else that is a problem already
				r.warn(x.key, "%s has the key of %s, and each use needs a key of its own. Delete it, and upkeep-agent "+
					"certificates --requests makes another; until then, %s", x.KeyFile, id.Connection.KeyFile, meaning[x.key])
			}
			x.Why = ErrSharedKey
		}
		cert, err := read(x.cert, x.File, readable)
		x.CertData = cert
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
			} else if x.Cert.NotAfter.Before(now.Add(WarnBefore)) {
				r.warn(x.cert, "%s: it expires on %s, and nobody has renewed it", x.File, x.Cert.NotAfter.Local().Format(time.DateOnly))
			}
		}
		if x.Why == nil {
			x.Why = err
		}
	}
	return id
}
