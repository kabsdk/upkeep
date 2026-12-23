package agentconfig

import (
	"crypto/x509"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

// What is wrong with a certificate never stops the agent. It is said where it is, and the one that can't be used has a Why.
func TestIdentity(t *testing.T) {
	const dir = "/etc/upkeep/tls/"
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	other, key := identitytest.New("Upkeep CA"), identitytest.Key()
	issue := func(change ...func(*x509.Certificate)) string {
		return string(identitytest.PEM(testCA.Issue(c.AgentName, &testKeys[1].PublicKey, change...)))
	}
	for _, x := range []struct {
		name, file, data string
		want             string // the warnings; every one says what it means until it is repaired, but for the last kind
		connection       bool   // which of the two can be used
		lease            bool
	}{
		{"all is well", "", "", "", true, true},
		{"no file for lease messages", "lease.pem", "-", "tls.lease_cert: /etc/upkeep/tls/lease.pem doesn't exist", true, false},
		{"no key for lease messages", "lease.key", "-", "tls.lease_key: /etc/upkeep/tls/lease.key doesn't exist", true, false},
		{"no CA", "ca.pem", "-", "tls.ca: /etc/upkeep/tls/ca.pem doesn't exist", false, false},
		{"no CRL", "crl.pem", "-", "tls.crl: /etc/upkeep/tls/crl.pem doesn't exist", true, true},
		{"a CA that is something else", "ca.pem", "hello", `tls.ca: /etc/upkeep/tls/ca.pem: it isn't a PEM file with a "CERTIFICATE"`, false, false},
		{"a CRL of another CA", "crl.pem", string(other.Revoke()), "tls.crl: /etc/upkeep/tls/crl.pem: a CRL that the CA didn't sign", true, true},
		{"a key that is something else", "agent.key", "hello", "tls.key: /etc/upkeep/tls/agent.key: it isn't a PEM file with one private key", false, true},
		{"another key", "agent.key", string(identitytest.KeyPEM(key)),
			"tls.cert: /etc/upkeep/tls/agent.pem: it is for another key than the one in /etc/upkeep/tls/agent.key", false, true},
		{"the connection's certificate for lease messages", "lease.pem", issue(identitytest.ForClient), "tls.lease_cert: /etc/upkeep/tls/lease.pem: it isn't for lease messages alone",
			true, false},
		{"expired", "lease.pem", issue(identitytest.ForLeases, func(c *x509.Certificate) { c.NotAfter = identitytest.Now.Add(-time.Hour) }),
			"tls.lease_cert: /etc/upkeep/tls/lease.pem: it expired on 2026-12-17", true, false},
		{"soon expired", "lease.pem", issue(identitytest.ForLeases, func(c *x509.Certificate) { c.NotAfter = identitytest.Now.AddDate(0, 0, 29) }),
			"tls.lease_cert: /etc/upkeep/tls/lease.pem: it expires on 2027-01-15, and nobody has renewed it", true, true},
	} {
		t.Run(x.name, func(t *testing.T) {
			m := machineFS()
			switch e := m[dir+x.file]; x.data {
			case "":
			case "-":
				delete(m, dir+x.file)
			default:
				e.head = x.data
				m[dir+x.file] = e
			}
			r := checkOn(c, m)
			if !r.OK() || len(r.Warnings) != min(1, len(x.want)) || len(r.Warnings) == 1 && !strings.HasPrefix(r.Warnings[0].String(), x.want) {
				t.Errorf("problems %v, warnings %v", r.Problems, r.Warnings)
			}
			id := c.Identity(m.files())
			if (id.Connection.Why == nil) != x.connection || (id.Lease.Why == nil) != x.lease {
				t.Errorf("the connection: %v; lease messages: %v", id.Connection.Why, id.Lease.Why)
			}
		})
	}
	// A machine that has none yet gets one warning, and not one for each file.
	none := machineFS()
	for p := range none {
		if strings.HasPrefix(p, dir) {
			delete(none, p)
		}
	}
	if r := checkOn(c, none); !r.OK() || len(r.Warnings) != 1 || r.Warnings[0].String() != "tls: there are no certificates yet, such as /etc/upkeep/tls/agent.pem; until there are, the agent won't connect to the Upkeep server" {
		t.Errorf("problems %v, warnings %v", r.Problems, r.Warnings)
	}
	// What a missing CA or CRL means. In a group, also for the lease.
	m := machineFS()
	delete(m, dir+"crl.pem")
	if r, id := checkOn(c, m), c.Identity(m.files()); len(r.Warnings) != 1 ||
		r.Warnings[0].String() != "tls.crl: /etc/upkeep/tls/crl.pem doesn't exist; until it does, the agent takes no lease messages once it is in a group" ||
		id.CAWhy != nil || id.CRLWhy == nil || id.Lease.Why != nil {
		t.Errorf("warnings %v; %+v", r.Warnings, id)
	}
	// A second CA, whose CRL was forgotten.
	m = machineFS()
	two := m[dir+"ca.pem"]
	two.head = string(identitytest.PEM(testCA.Cert, identitytest.New("Upkeep CA 2").Cert))
	m[dir+"ca.pem"] = two
	if r := checkOn(c, m); !r.OK() || len(r.Warnings) != 1 || !strings.HasPrefix(r.Warnings[0].String(), "tls.crl: /etc/upkeep/tls/crl.pem has no CRL of ") {
		t.Errorf("problems %v, warnings %v", r.Problems, r.Warnings)
	}
	delete(m, dir+"crl.pem")
	grouped, err := Parse([]byte(base + group))
	if err != nil {
		t.Fatal(err)
	}
	delete(m, dir+"ca.pem")
	if r, id := checkOn(grouped, m), grouped.Identity(m.files()); len(r.Warnings) != 2 ||
		r.Warnings[0].String() != "tls.ca: /etc/upkeep/tls/ca.pem doesn't exist; until it does, the agent won't connect to the Upkeep server, "+
			"nor take lease messages, and its group gets no lease" ||
		id.CAWhy == nil || id.CRLWhy == nil || id.Lease.Why == nil || id.Connection.Why == nil {
		t.Errorf("warnings %v; %+v", r.Warnings, id)
	}

	// One key for both uses: the lease's can't be used, also before there is a certificate for it.
	for _, lease := range []bool{true, false} {
		m = machineFS()
		m.certify(c.AgentName)
		e := m[dir+"lease.key"]
		e.head = string(identitytest.KeyPEM(testKeys[0]))
		m[dir+"lease.key"] = e
		if !lease {
			delete(m, dir+"lease.pem")
		}
		id := c.Identity(m.files())
		r := Check(c, m.files())
		// The second is about the certificate: it is for another key, or isn't there.
		if !r.OK() || len(r.Warnings) != 2 || !strings.HasPrefix(r.Warnings[0].String(), "tls.lease_key: /etc/upkeep/tls/lease.key has the key of /etc/upkeep/tls/agent.key") ||
			!errors.Is(id.Lease.Why, ErrSharedKey) || id.Connection.Why != nil {
			t.Errorf("with a certificate %v: problems %v, warnings %v; %v", lease, r.Problems, r.Warnings, id.Lease.Why)
		}
	}
	same, err := Parse([]byte(base + "tls: {lease_key: /etc/upkeep/tls/agent.key}\n"))
	if err != nil {
		t.Fatal(err)
	}
	m = machineFS()
	m.certify(same.AgentName)
	if r, id := Check(same, m.files()), same.Identity(m.files()); len(r.Problems) != 1 || r.Problems[0].Field != "tls.lease_key" ||
		!strings.Contains(r.Problems[0].String(), "it is tls.key's file too") || !errors.Is(id.Lease.Why, ErrSharedKey) {
		t.Errorf("problems %v; %v", r.Problems, id.Lease.Why)
	}

	// A certificate in a key's file: certificates --install would write it over the key.
	over, err := Parse([]byte(base + "tls: {cert: /etc/upkeep/tls/lease.key}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if r := Check(over, m.files()); !slices.ContainsFunc(r.Problems, func(p Problem) bool {
		return p.Field == "tls.lease_key" && strings.Contains(p.String(), "it is tls.cert's file too")
	}) {
		t.Errorf("problems %v", r.Problems)
	}

	// A key that others can read isn't one any more.
	m = machineFS()
	m[dir+"lease.key"] = fakeEntry{mode: fs.FileMode(0o640)}
	if r := checkOn(c, m); len(r.Problems) != 1 || r.Problems[0].Field != "tls.lease_key" {
		t.Errorf("problems %v", r.Problems)
	}
}
