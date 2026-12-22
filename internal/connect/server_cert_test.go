package connect

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"

	"github.com/kabsdk/upkeep/internal/identity"
	"github.com/kabsdk/upkeep/internal/identity/identitytest"
)

// The Upkeep server's certificate is revoked, as after somebody broke into it.
func TestRevokedServerIsRefused(t *testing.T) {
	w := newWorld(t, "a.example.com")
	data, err := os.ReadFile(filepath.Join(w.dir, "s.pem"))
	if err != nil {
		t.Fatal(err)
	}
	server, err := identity.ReadCertificate(data)
	if err != nil {
		t.Fatal(err)
	}
	s := w.settings("a.example.com", false)
	s.CRL = string(w.ca.Revoke(server))
	w.agent(t, s).expectState(false, "the certificate of the Upkeep server at "+w.addr+": it is revoked")
}

// The server's certificate is from a CA whose CRL the agent hasn't.
func TestServerOfCAWithoutCRLIsRefused(t *testing.T) {
	w := newWorld(t, "a.example.com")
	second := identitytest.New("Upkeep CA 2")
	key := identitytest.Key()
	s := w.settings("a.example.com", false)
	s.Cert = string(identitytest.PEM(second.Issue("a.example.com", &key.PublicKey, identitytest.ForClient)))
	s.Key = string(identitytest.KeyPEM(key))
	s.CA, s.CRL = string(identitytest.PEM(w.ca.Cert, second.Cert)), string(second.Revoke())
	w.agent(t, s).expectState(false, "the certificate of the Upkeep server at "+w.addr+`: there is no CRL of "CN=Upkeep CA"`)
}

// Only a certificate for the server's use is the server's.
func TestWhoTheServerIs(t *testing.T) {
	w := newWorld(t, "a.example.com")
	for name, use := range map[string]func(*x509.Certificate){"an agent's certificate": identitytest.ForClient, "for lease messages": identitytest.ForLeases} {
		t.Run(name, func(t *testing.T) {
			key := identitytest.Key()
			cert := w.ca.Issue(serverName, &key.PublicKey, use)
			l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{NextProtos: []string{"h2"},
				Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}}})
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					c.(*tls.Conn).Handshake()
					c.Close()
				}
			}()
			s := w.settings("a.example.com", false)
			s.Address = l.Addr().String()
			w.agent(t, s).expectState(false, "the certificate of the Upkeep server at "+s.Address+": it isn't for the Upkeep server alone")
		})
	}
}
