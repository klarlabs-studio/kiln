// Package cosignkey makes and reads cosign key pairs in cosign's own format,
// in memory.
//
// `cosign generate-key-pair` writes the private key to a file, and on a box
// that is the one thing a repository key must never touch (ADR 0012). The
// format is small and stable: a PKCS#8 ECDSA P-256 key, sealed with NaCl
// secretbox under a scrypt-derived key, as JSON inside an "ENCRYPTED SIGSTORE
// PRIVATE KEY" PEM block. kiln writes it with an empty password, because the
// key's protection at rest is SOPS. Checked against keys cosign v3.1.6
// writes, and cosign reads these.
package cosignkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"

	"golang.org/x/crypto/nacl/secretbox"
	"golang.org/x/crypto/scrypt"
)

const (
	privateType = "ENCRYPTED SIGSTORE PRIVATE KEY"
	publicType  = "PUBLIC KEY"
	// cosign's scrypt parameters.
	scryptN, scryptR, scryptP = 1 << 16, 8, 1
	keyLen                    = 32
	saltLen                   = 32
	nonceLen                  = 24
)

// ErrKDFParams reports scrypt parameters outside the sets sigstore accepts.
var ErrKDFParams = errors.New("cosignkey: scrypt parameters sigstore does not accept")

// acceptedScryptN are the N values sigstore's encrypted-key package opens,
// each with r=8 and p=1: cosign wrote 2^15 and writes 2^16, and 2^17 is the
// stronger set it accepts. The file names its own parameters and a commit can
// replace the file (ADR 0012, S8), so anything else is refused before scrypt
// runs: N=2^30 with r=8 asks for a terabyte.
var acceptedScryptN = map[int]bool{1 << 15: true, 1 << 16: true, 1 << 17: true}

type sealed struct {
	KDF struct {
		Name   string `json:"name"`
		Params struct {
			N int `json:"N"`
			R int `json:"r"`
			P int `json:"p"`
		} `json:"params"`
		Salt []byte `json:"salt"`
	} `json:"kdf"`
	Cipher struct {
		Name  string `json:"name"`
		Nonce []byte `json:"nonce"`
	} `json:"cipher"`
	Ciphertext []byte `json:"ciphertext"`
}

// Generate returns a new key pair: the private key in cosign's encrypted
// format with an empty password, and the public key as PKIX PEM. The caller
// owns privPEM and should zero it.
func Generate() (privPEM, pubPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("cosignkey: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("cosignkey: %w", err)
	}
	defer zero(der)

	var s sealed
	s.KDF.Name = "scrypt"
	s.KDF.Params.N, s.KDF.Params.R, s.KDF.Params.P = scryptN, scryptR, scryptP
	s.KDF.Salt = random(saltLen)
	s.Cipher.Name = "nacl/secretbox"
	s.Cipher.Nonce = random(nonceLen)

	k, err := derive(nil, s)
	if err != nil {
		return nil, nil, err
	}
	defer zero(k[:])
	var nonce [nonceLen]byte
	copy(nonce[:], s.Cipher.Nonce)
	s.Ciphertext = secretbox.Seal(nil, der, &nonce, k)

	body, err := json.Marshal(s)
	if err != nil {
		return nil, nil, fmt.Errorf("cosignkey: %w", err)
	}
	pub, err := PublicPEM(key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: privateType, Bytes: body}), pub, nil
}

// Decrypt opens a cosign private key with password (nil for none).
func Decrypt(privPEM, password []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(privPEM)
	if block == nil || (block.Type != privateType && block.Type != "ENCRYPTED COSIGN PRIVATE KEY") {
		return nil, errors.New("cosignkey: not a cosign private key")
	}
	var s sealed
	if err := json.Unmarshal(block.Bytes, &s); err != nil {
		return nil, fmt.Errorf("cosignkey: not a cosign private key: %w", err)
	}
	if s.KDF.Name != "scrypt" || s.Cipher.Name != "nacl/secretbox" || len(s.Cipher.Nonce) != nonceLen {
		return nil, errors.New("cosignkey: unsupported key encryption")
	}
	if p := s.KDF.Params; !acceptedScryptN[p.N] || p.R != scryptR || p.P != scryptP {
		return nil, fmt.Errorf("%w: N=%d r=%d p=%d", ErrKDFParams, p.N, p.R, p.P)
	}
	k, err := derive(password, s)
	if err != nil {
		return nil, err
	}
	defer zero(k[:])
	var nonce [nonceLen]byte
	copy(nonce[:], s.Cipher.Nonce)
	der, ok := secretbox.Open(nil, s.Ciphertext, &nonce, k)
	if !ok {
		return nil, errors.New("cosignkey: the key does not open with this password")
	}
	defer zero(der)
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, errors.New("cosignkey: the decrypted key does not parse")
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("cosignkey: not an ECDSA key")
	}
	return key, nil
}

func derive(password []byte, s sealed) (*[keyLen]byte, error) {
	p := s.KDF.Params
	b, err := scrypt.Key(password, s.KDF.Salt, p.N, p.R, p.P, keyLen)
	if err != nil {
		return nil, fmt.Errorf("cosignkey: %w", err)
	}
	var k [keyLen]byte
	copy(k[:], b)
	zero(b)
	return &k, nil
}

// PublicPEM is the key's public half as cosign writes it.
func PublicPEM(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("cosignkey: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: publicType, Bytes: der}), nil
}

// Fingerprint is the SHA-256 of a public key's DER, for an operator to match
// what a box signs with against what RollOps trusts.
func Fingerprint(pubPEM []byte) (string, error) {
	rest := pubPEM
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return "", errors.New("cosignkey: no public key")
		}
		if block.Type == publicType {
			sum := sha256.Sum256(block.Bytes)
			return "sha256:" + hex.EncodeToString(sum[:]), nil
		}
	}
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails on supported platforms
	return b
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
