// Package sopsage reads and writes the one kind of SOPS document kiln keeps:
// a single secret in binary mode, encrypted to age recipients (ADR 0012).
//
// kiln decrypts in its own process rather than running `sops decrypt`. The
// binary would need the age identity, and the only ways to hand it over are an
// environment variable (SOPS_AGE_KEY, readable by every process of the same
// user for as long as sops runs) or a file. In-process, the identity never
// leaves kiln.
//
// The format is SOPS's own, so operators keep the sops CLI for everything
// else: `sops decrypt` to inspect a file, `sops updatekeys` to re-encrypt it to
// a new box, `sops rotate` for a fresh data key. The fixtures this package is
// tested against were written by sops 3.13.3.
//
// What a binary-mode document is, as sops writes it:
//
//	{"data": "ENC[AES256_GCM,data:…,iv:…,tag:…,type:str]",
//	 "sops": {"age": [{"recipient": "age1…", "enc": "<armored age file>"}],
//	          "lastmodified": "…", "mac": "ENC[…]", "version": "…"}}
//
// The age files each wrap the same 32-byte data key. The value is AES-256-GCM
// under that key, with the value's path ("data:") as additional data. The MAC
// is the upper-case hex SHA-512 of every plaintext value, encrypted the same
// way with the last-modified time as additional data, so a changed value, a
// value moved from another file or a rolled-back timestamp is refused.
package sopsage

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"filippo.io/age"
	"filippo.io/age/armor"
)

// ErrNoMatchingIdentity reports that none of the document's age stanzas opens
// with the identities given: the file was encrypted for another box.
var ErrNoMatchingIdentity = errors.New("sopsage: no age identity given matches the file")

// ErrMalformed reports a document that is not a single binary-mode value.
var ErrMalformed = errors.New("sopsage: not a sops binary-mode document")

// ErrTampered reports a value or MAC that fails authentication.
var ErrTampered = errors.New("sopsage: the document does not authenticate")

const (
	// dataPath is the additional data sops binds the single value to: its
	// tree path, each key followed by a colon.
	dataPath = "data:"
	// keySize is the AES-256 data key, and nonceSize the IV sops uses.
	keySize   = 32
	nonceSize = 32
	// writtenVersion is the sops release whose output Encrypt reproduces;
	// sops reads the field when it opens the file.
	writtenVersion = "3.13.3"
)

// encValue matches sops's encrypted-value syntax.
var encValue = regexp.MustCompile(`^ENC\[AES256_GCM,data:([^,]*),iv:([^,]+),tag:([^,]+),type:([a-z]+)\]$`)

type ageStanza struct {
	Recipient string `json:"recipient"`
	Enc       string `json:"enc"`
}

type metadata struct {
	Age          []ageStanza `json:"age"`
	LastModified string      `json:"lastmodified"`
	MAC          string      `json:"mac"`
	Version      string      `json:"version"`
	// These change what is encrypted or what the MAC covers. A binary-mode
	// file never sets them, and a reader that ignored them would compute the
	// wrong answer, so their presence is a refusal.
	MACOnlyEncrypted  bool   `json:"mac_only_encrypted,omitempty"`
	EncryptedRegex    string `json:"encrypted_regex,omitempty"`
	UnencryptedRegex  string `json:"unencrypted_regex,omitempty"`
	EncryptedSuffix   string `json:"encrypted_suffix,omitempty"`
	UnencryptedSuffix string `json:"unencrypted_suffix,omitempty"`
}

type document struct {
	Data string   `json:"data"`
	Sops metadata `json:"sops"`
}

// Decrypt returns the plaintext of a binary-mode document. The caller owns
// the slice and should zero it when done.
//
// Errors name the file's recipients, which are public, and never any part of
// the plaintext.
func Decrypt(doc []byte, identities ...age.Identity) ([]byte, error) {
	d, err := parse(doc)
	if err != nil {
		return nil, err
	}
	key, err := dataKey(d.Sops.Age, identities)
	if err != nil {
		return nil, err
	}
	defer zero(key)

	plain, err := open(d.Data, key, dataPath)
	if err != nil {
		return nil, err
	}
	if err := checkMAC(d.Sops, key, plain); err != nil {
		zero(plain)
		return nil, err
	}
	return plain, nil
}

func parse(doc []byte) (document, error) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	// Binary mode has exactly two top-level keys. Anything else is a JSON or
	// YAML-mode file with several values, whose MAC this package does not
	// compute.
	dec.DisallowUnknownFields()
	var d document
	if err := dec.Decode(&d); err != nil {
		return document{}, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	m := d.Sops
	switch {
	case d.Data == "":
		return document{}, fmt.Errorf("%w: no data value", ErrMalformed)
	case len(m.Age) == 0:
		return document{}, fmt.Errorf("%w: no age recipients", ErrMalformed)
	case m.MAC == "":
		return document{}, fmt.Errorf("%w: no MAC", ErrTampered)
	case m.MACOnlyEncrypted, m.EncryptedRegex != "", m.UnencryptedRegex != "",
		m.EncryptedSuffix != "", m.UnencryptedSuffix != "":
		return document{}, fmt.Errorf("%w: partial-encryption rules are not used for a key file", ErrMalformed)
	}
	return d, nil
}

// dataKey unwraps the data key from the first stanza an identity opens.
func dataKey(stanzas []ageStanza, identities []age.Identity) ([]byte, error) {
	if len(identities) == 0 {
		return nil, ErrNoMatchingIdentity
	}
	recipients := make([]string, 0, len(stanzas))
	for _, s := range stanzas {
		recipients = append(recipients, abbreviate(s.Recipient))
		r, err := age.Decrypt(armor.NewReader(strings.NewReader(s.Enc)), identities...)
		if err != nil {
			var miss *age.NoIdentityMatchError
			if errors.As(err, &miss) {
				continue
			}
			return nil, fmt.Errorf("%w: age stanza for %s: %w", ErrMalformed, abbreviate(s.Recipient), err)
		}
		key := make([]byte, keySize+1)
		n, err := io.ReadFull(r, key)
		if !errors.Is(err, io.ErrUnexpectedEOF) || n != keySize {
			zero(key)
			return nil, fmt.Errorf("%w: the data key for %s is not %d bytes", ErrMalformed, abbreviate(s.Recipient), keySize)
		}
		return key[:keySize], nil
	}
	return nil, fmt.Errorf("%w: the file is encrypted for %s", ErrNoMatchingIdentity, strings.Join(recipients, ", "))
}

// abbreviate shortens a post-quantum recipient, which runs to two thousand
// characters, to something a person can match by eye. The text comes from
// the document, which a commit writes, and goes into errors that reach logs
// and the run ledger, so anything that is not a printable character is
// replaced first: no terminal escape, line break or bidi override.
func abbreviate(r string) string {
	r = strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return '?'
	}, r)
	if utf8.RuneCountInString(r) <= 72 {
		return r
	}
	rs := []rune(r)
	return string(rs[:40]) + "…" + string(rs[len(rs)-12:])
}

// open authenticates and decrypts one ENC[…] value.
func open(value string, key []byte, aad string) ([]byte, error) {
	m := encValue.FindStringSubmatch(value)
	if m == nil {
		return nil, fmt.Errorf("%w: the value is not encrypted", ErrMalformed)
	}
	if m[4] != "str" {
		return nil, fmt.Errorf("%w: the value is a %s, not a string", ErrMalformed, m[4])
	}
	data, err1 := base64.StdEncoding.DecodeString(m[1])
	iv, err2 := base64.StdEncoding.DecodeString(m[2])
	tag, err3 := base64.StdEncoding.DecodeString(m[3])
	if err := errors.Join(err1, err2, err3); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMalformed, err)
	}
	gcm, err := newGCM(key, len(iv))
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, iv, append(data, tag...), []byte(aad))
	if err != nil {
		return nil, ErrTampered
	}
	return plain, nil
}

func newGCM(key []byte, nonce int) (cipher.AEAD, error) {
	if nonce == 0 {
		return nil, fmt.Errorf("%w: empty IV", ErrMalformed)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("sopsage: %w", err)
	}
	gcm, err := cipher.NewGCMWithNonceSize(block, nonce)
	if err != nil {
		return nil, fmt.Errorf("sopsage: %w", err)
	}
	return gcm, nil
}

// checkMAC compares the stored MAC with the one the plaintext gives.
func checkMAC(m metadata, key, plain []byte) error {
	aad, err := macAAD(m.LastModified)
	if err != nil {
		return err
	}
	stored, err := open(m.MAC, key, aad)
	if err != nil {
		return ErrTampered
	}
	if subtle.ConstantTimeCompare(stored, mac(plain)) != 1 {
		return ErrTampered
	}
	return nil
}

// macAAD is the last-modified time as sops formats it, which is how it
// authenticates the MAC: reparsed and printed in RFC 3339.
func macAAD(lastModified string) (string, error) {
	t, err := time.Parse(time.RFC3339, lastModified)
	if err != nil {
		return "", fmt.Errorf("%w: lastmodified: %w", ErrMalformed, err)
	}
	return t.Format(time.RFC3339), nil
}

func mac(plain []byte) []byte {
	sum := sha512.Sum512(plain)
	return []byte(strings.ToUpper(hex.EncodeToString(sum[:])))
}

// Encrypt writes plain as a binary-mode document readable by sops and by
// Decrypt, for every recipient given. now is recorded as the last-modified
// time.
func Encrypt(plain []byte, recipients []string, now time.Time) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("sopsage: nothing to encrypt")
	}
	// sops keeps the value as a JSON string; bytes that aren't UTF-8 would
	// not survive the round trip. A PEM key is ASCII.
	if !utf8.Valid(plain) {
		return nil, errors.New("sopsage: the plaintext is not text; sops binary mode stores it as a string")
	}
	if len(recipients) == 0 {
		return nil, errors.New("sopsage: no recipients")
	}

	key := make([]byte, keySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("sopsage: %w", err)
	}
	defer zero(key)

	stanzas := make([]ageStanza, 0, len(recipients))
	for _, r := range recipients {
		s, err := wrap(key, r)
		if err != nil {
			return nil, err
		}
		stanzas = append(stanzas, s)
	}

	data, err := seal(plain, key, dataPath)
	if err != nil {
		return nil, err
	}
	modified := now.UTC().Truncate(time.Second).Format(time.RFC3339)
	sum := mac(plain)
	sealedMAC, err := seal(sum, key, modified)
	if err != nil {
		return nil, err
	}

	out, err := json.MarshalIndent(document{
		Data: data,
		Sops: metadata{Age: stanzas, LastModified: modified, MAC: sealedMAC, Version: writtenVersion},
	}, "", "\t")
	if err != nil {
		return nil, fmt.Errorf("sopsage: %w", err)
	}
	return append(out, '\n'), nil
}

// wrap age-encrypts the data key to one recipient, armored, as sops stores it.
// Only a post-quantum recipient: a classic X25519 one would let whoever
// copies the committed file decrypt it once X25519 falls (#272).
func wrap(key []byte, recipient string) (ageStanza, error) {
	rs, err := age.ParsePostQuantumRecipients(strings.NewReader(recipient))
	if err != nil || len(rs) != 1 {
		if strings.HasPrefix(strings.TrimSpace(recipient), "age1") && !strings.HasPrefix(strings.TrimSpace(recipient), "age1pq1") {
			return ageStanza{}, fmt.Errorf("sopsage: %q is a classic X25519 recipient, not post-quantum: what is encrypted to it "+
				"can be decrypted once X25519 falls; give a post-quantum one (age1pq1…), which kiln signing identity creates",
				abbreviate(recipient))
		}
		return ageStanza{}, fmt.Errorf("sopsage: %q is not one post-quantum age recipient (age1pq1…, which kiln signing identity creates)",
			abbreviate(recipient))
	}
	var buf bytes.Buffer
	aw := armor.NewWriter(&buf)
	w, err := age.Encrypt(aw, rs[0])
	if err != nil {
		return ageStanza{}, fmt.Errorf("sopsage: %w", err)
	}
	if _, err := w.Write(key); err != nil {
		return ageStanza{}, fmt.Errorf("sopsage: %w", err)
	}
	if err := w.Close(); err != nil {
		return ageStanza{}, fmt.Errorf("sopsage: %w", err)
	}
	if err := aw.Close(); err != nil {
		return ageStanza{}, fmt.Errorf("sopsage: %w", err)
	}
	return ageStanza{Recipient: recipient, Enc: buf.String() + "\n"}, nil
}

// seal encrypts one value in sops's ENC[…] syntax.
func seal(plain, key []byte, aad string) (string, error) {
	iv := make([]byte, nonceSize)
	if _, err := rand.Read(iv); err != nil {
		return "", fmt.Errorf("sopsage: %w", err)
	}
	gcm, err := newGCM(key, nonceSize)
	if err != nil {
		return "", err
	}
	sealed := gcm.Seal(nil, iv, plain, []byte(aad))
	ct, tag := sealed[:len(sealed)-gcm.Overhead()], sealed[len(sealed)-gcm.Overhead():]
	enc := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("ENC[AES256_GCM,data:%s,iv:%s,tag:%s,type:str]", enc(ct), enc(iv), enc(tag)), nil
}

// Recipients returns the public recipient of each identity kiln can use.
// Public: safe to print, and what an operator matches against a file.
func Recipients(ids []age.Identity) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		switch v := id.(type) {
		case *age.X25519Identity:
			out = append(out, v.Recipient().String())
		case *age.HybridIdentity:
			out = append(out, v.Recipient().String())
		}
	}
	return out
}

// Zero overwrites b. Exported so callers can clear what Decrypt returned.
func Zero(b []byte) { zero(b) }

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// PostQuantum reports whether recipient is a hybrid ML-KEM-768 + X25519 age
// recipient (age1pq1…), the only kind age 1.4's ParsePostQuantumRecipients
// accepts. Every other recipient is not: a classic X25519 one, whose
// ciphertext can be decrypted once X25519 falls (#272), and any plugin
// recipient (age1<name>1…), which age refuses there whatever the plugin does.
func PostQuantum(recipient string) bool {
	rs, err := age.ParsePostQuantumRecipients(strings.NewReader(recipient))
	return err == nil && len(rs) == 1
}

// ClassicRecipients returns the recipients of doc's age stanzas that are not
// post-quantum, as PostQuantum decides: a plugin recipient is among them. Any one of them is enough to harvest the data key, and with
// it the value: a file encrypted to a post-quantum recipient and a classic
// one is as exposed as a classic-only file. Recipients are public.
func ClassicRecipients(doc []byte) ([]string, error) {
	d, err := parse(doc)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range d.Sops.Age {
		if !PostQuantum(s.Recipient) {
			out = append(out, abbreviate(s.Recipient))
		}
	}
	return out, nil
}
