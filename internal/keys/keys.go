// Package keys has what says which machine somebody is: a key that the machine made, or that its owner made for it (decision 91), and the
// key's hash, which the lists of the others have (decision 81).
package keys

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// Kind is what a machine is to the others. One machine can be both, with a key for each.
type Kind string

// The kinds.
const (
	Agent  Kind = "agent"
	Server Kind = "server"
)

// Hash is the SHA-256 of a public key, in the form that certificates have it.
type Hash [sha256.Size]byte

const (
	hashStart = "sha256//" // as curl writes it
	hashLen   = len(hashStart) + 44
)

func (h Hash) String() string { return hashStart + base64.StdEncoding.EncodeToString(h[:]) }

// Short is the beginning of a hash, for people to compare. Nothing is decided by it.
func (h Hash) Short() string { return h.String()[:len(hashStart)+8] + "…" }

// MarshalText and UnmarshalText are for the files and messages that have a hash.
func (h Hash) MarshalText() ([]byte, error) { return []byte(h.String()), nil }

// UnmarshalText reads what MarshalText wrote.
func (h *Hash) UnmarshalText(b []byte) (err error) {
	*h, err = ParseHash(string(b))
	return err
}

// ParseHash reads a hash as String writes it, and no other spelling of it.
func ParseHash(s string) (h Hash, err error) {
	switch b, err := base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(s, hashStart)); {
	case !strings.HasPrefix(s, hashStart):
		return h, errors.New("a key's hash begins with " + hashStart)
	case len(s) < hashLen:
		return h, fmt.Errorf("the key's hash has %d characters, and not %d: its end is missing", len(s), hashLen)
	case len(s) > hashLen:
		return h, fmt.Errorf("the key's hash has %d characters, and not %d", len(s), hashLen)
	case err != nil || len(b) != len(h):
		return h, errors.New("the key's hash is not one: a character in it is wrong")
	default:
		return Hash(b), nil
	}
}

// Of is the hash of a public key.
func Of(public crypto.PublicKey) (Hash, error) {
	der, err := x509.MarshalPKIXPublicKey(public)
	return sha256.Sum256(der), err
}

// Key is a machine's key, with whose it is.
type Key struct {
	Kind Kind
	Name string
	// ML-DSA-87 (FIPS 204). Its hash is what the lists have.
	Main *mldsa.PrivateKey
	// The server's alone: P-384, for the programs of others that cannot check the first, such as a proxy on an older system. No list
	// has it, and no agent takes it.
	Other *ecdsa.PrivateKey
}

// New makes a key.
func New(kind Kind, name string) (*Key, error) {
	k := &Key{Kind: kind, Name: name}
	var err error
	if k.Main, err = mldsa.GenerateKey(mldsa.MLDSA87()); err == nil && kind == Server {
		k.Other, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	}
	return k, err
}

// Hash is the key's in the lists.
func (k *Key) Hash() Hash {
	h, err := Of(k.Main.Public())
	if err != nil {
		panic(err) // of a key of this kind there is always one
	}
	return h
}

// Line is the machine's in the lists of the others.
func (k *Key) Line() string { return fmt.Sprintf("%s %s %s", k.Kind, k.Name, k.Hash()) }

// The keys' files. The agent's is root's, and the server's the user's that the server runs as.
const (
	AgentFile  = "/etc/upkeep/agent.key"
	ServerFile = "/etc/upkeep/server.key"
	ServerUser = "upkeep-server"
)

const pemKey = "PRIVATE KEY"

// MaxFile is the longest that a key's file may be.
const MaxFile = 4 << 10

// File is the key as it is in its file: whose it is, and then the key, or the server's two.
func (k *Key) File() ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s\n", k.Kind, k.Name)
	for _, key := range k.all() {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		if err := pem.Encode(&b, &pem.Block{Type: pemKey, Bytes: der}); err != nil {
			return nil, err
		}
	}
	return b.Bytes(), nil
}

func (k *Key) all() []crypto.Signer {
	if k.Kind == Server {
		return []crypto.Signer{k.Main, k.Other}
	}
	return []crypto.Signer{k.Main}
}

// OtherMachineError says that a key was made for another machine than the one that has it: a copy, or one that was renamed.
type OtherMachineError struct{ Made, Is string }

func (e *OtherMachineError) Error() string {
	return fmt.Sprintf("the key in it was made for %s, and this is %s. Somebody copied the machine or its files, or renamed it", e.Made, e.Is)
}

var errNoKey = errors.New("it is not a key's file, which has the machine's name and then the key")

// Read reads a key's file. The errors never have anything of what is in it but a machine's name.
func Read(data []byte, kind Kind, name string) (*Key, error) {
	first, rest, _ := bytes.Cut(data, []byte("\n"))
	made := strings.TrimSpace(string(first))
	k := &Key{Kind: kind, Name: name}
	if len(data) > MaxFile {
		return nil, errNoKey
	}
	var got []any
	for {
		b, after := pem.Decode(rest)
		if b == nil {
			break
		}
		if b.Type != pemKey || len(b.Headers) > 0 || len(bytes.TrimSpace(rest[:bytes.Index(rest, []byte("-----"))])) > 0 {
			return nil, errNoKey
		}
		key, err := x509.ParsePKCS8PrivateKey(b.Bytes)
		if err != nil {
			return nil, errors.New("the key in it is damaged") // the error could say of what
		}
		got, rest = append(got, key), after
	}
	if len(bytes.TrimSpace(rest)) > 0 || len(got) == 0 || bytes.Count(data, []byte("-----BEGIN")) != len(got) {
		return nil, errNoKey
	}
	k.Main, _ = got[0].(*mldsa.PrivateKey)
	if k.Main == nil || k.Main.PublicKey().Parameters() != mldsa.MLDSA87() {
		return nil, errors.New("the key in it is not an ML-DSA-87 key")
	}
	if kind == Server && len(got) == 2 {
		k.Other, _ = got[1].(*ecdsa.PrivateKey)
	}
	if kind == Server && (k.Other == nil || k.Other.Curve != elliptic.P384()) || kind == Agent && len(got) != 1 {
		return nil, fmt.Errorf("it does not have the keys of %s", article(kind))
	}
	if made != string(kind)+" "+name {
		if n := Made(data, kind); n != "" {
			return nil, &OtherMachineError{Made: n, Is: name}
		}
		return nil, fmt.Errorf("its first line is not %q", string(kind)+" "+name)
	}
	return k, nil
}

// Made is the name of the machine that the key in a file was made for, by the file's first line, or "" if that is not one.
func Made(data []byte, kind Kind) string {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	k, name, ok := strings.Cut(strings.TrimSpace(string(first)), " ")
	if !ok || Kind(k) != kind || NameProblem(name) != "" {
		return ""
	}
	return name
}

func article(k Kind) string {
	if k == Server {
		return "an Upkeep server"
	}
	return "an agent"
}
