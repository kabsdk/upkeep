package keys

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Exchanges are how the two ends of an agent's connection agree on its secret: only ways that a quantum computer does not break, as whoever
// records the connection today could else read it then.
var Exchanges = []tls.CurveID{tls.X25519MLKEM768, tls.SecP384r1MLKEM1024}

// clientSigns is what a client's signature in a TLS 1.3 handshake covers, up to the hash of the handshake so far (RFC 8446, 4.4.3).
var clientSigns = []byte(strings.Repeat(" ", 64) + "TLS 1.3, client CertificateVerify\x00")

// SignHandshake signs a client's part of the TLS handshake that has this hash. The agent's root process does that for upkeep-connect, which
// may be in somebody else's hands, so nothing else can be made of the signature: whatever the 32 or 48 bytes are, it is not a server's part
// of a handshake, and no lease message.
func (k *Key) SignHandshake(hash []byte) ([]byte, error) {
	if len(hash) != 32 && len(hash) != 48 { // SHA-256 and SHA-384, which TLS 1.3 has
		return nil, fmt.Errorf("a handshake's hash has 32 or 48 bytes, and not %d", len(hash))
	}
	if k.Kind != Agent {
		return nil, errors.New("only an agent's key signs a client's part of a handshake")
	}
	return k.Main.Sign(nil, append(bytes.Clone(clientSigns), hash...), crypto.Hash(0))
}

// Elsewhere is a key that another process has: it signs a client's part of a handshake there, and nothing else.
type Elsewhere struct {
	Key  *mldsa.PublicKey
	Sign func(hash []byte) ([]byte, error)
}

// Signer is the key as TLS uses it.
func (e Elsewhere) Signer() crypto.Signer { return elsewhere{e} }

type elsewhere struct{ e Elsewhere }

func (s elsewhere) Public() crypto.PublicKey { return s.e.Key }

func (s elsewhere) Sign(_ io.Reader, message []byte, _ crypto.SignerOpts) ([]byte, error) {
	hash, ok := bytes.CutPrefix(message, clientSigns)
	if !ok {
		return nil, errors.New("this key only signs a client's part of a handshake")
	}
	return s.e.Sign(hash)
}

// Shown is whom the other end of a connection says that it is, and its key. The name is only what it says, and that it has the key is only
// sure once the handshake is finished: until then this may refuse somebody, and let in nobody.
func Shown(cs tls.ConnectionState) (name string, key Hash, err error) {
	if len(cs.PeerCertificates) != 1 {
		return "", key, fmt.Errorf("it shows %d certificates, and Upkeep's programs show one", len(cs.PeerCertificates))
	}
	c := cs.PeerCertificates[0]
	if p, ok := c.PublicKey.(*mldsa.PublicKey); !ok || p.Parameters() != mldsa.MLDSA87() {
		return "", key, fmt.Errorf("it shows a key of another kind (%s) than Upkeep's programs have", c.PublicKeyAlgorithm)
	}
	if len(c.DNSNames) != 1 || NameProblem(c.DNSNames[0]) != "" {
		return "", key, errors.New("its certificate is not for one machine")
	}
	key, err = Of(c.PublicKey)
	return c.DNSNames[0], key, err
}
