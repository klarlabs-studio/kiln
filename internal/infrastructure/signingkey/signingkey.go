// Package signingkey opens a repository's cosign key: SOPS-encrypted in the
// repository, decrypted with the box's age identity from the keychain, and
// handed to cosign through a pipe (ADR 0012).
//
// What never happens here, and the tests hold it to: the identity or the
// decrypted key in an environment variable, in a file, in a string that could
// reach a log, or in any child process but the cosign that signs. And no
// other key source is ever tried when this one fails.
package signingkey

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"filippo.io/age"

	"go.klarlabs.de/kiln/internal/infrastructure/cosignkey"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/sopsage"
)

const (
	// Scheme marks a KILN_COSIGN_KEY that names a SOPS file in the repository.
	Scheme = "sops://"
	// KeychainService is the keychain item's service; the account is the box.
	KeychainService = "de.klarlabs.kiln.signing"
	// CosignKeyArg is what cosign's --key gets: the pipe on fd 3.
	CosignKeyArg = "/dev/fd/3"
	// SecurityPath is the only `security` kiln runs: by absolute path, so a
	// `security` planted earlier on PATH is never handed the identity.
	SecurityPath = "/usr/bin/security"
	// DefaultPath is where `kiln signing init` writes the encrypted key.
	DefaultPath = ".kiln/signing/cosign.key.sops.json"

	identityPrefix = "keychain:"
	// maxKeyFile bounds what is read from the commit; an encrypted cosign key
	// is about 2 KiB with a post-quantum recipient.
	maxKeyFile = 64 << 10
	// maxPEM bounds the plaintext so a whole key fits in a pipe's buffer and
	// is written before cosign starts. An ECDSA key is under 1 KiB.
	maxPEM = 8 << 10
	// keychainTimeout bounds the identity read: a read that is going to
	// succeed takes milliseconds, and one waiting on a dialog never returns.
	keychainTimeout = 5 * time.Second
	// securityItemNotFound is errSecItemNotFound as `security` exits with it.
	securityItemNotFound = 44
)

var (
	// ErrIdentityMissing reports no usable age identity in the keychain item.
	ErrIdentityMissing = errors.New("signingkey: no age identity in the keychain")
	// ErrIdentityBlocked reports a keychain read that did not answer.
	ErrIdentityBlocked = errors.New("signingkey: the keychain did not answer")
	// ErrIdentityRefused reports an item that exists but was not handed over.
	ErrIdentityRefused = errors.New("signingkey: the keychain refused the identity")
	// ErrIdentityMaterial reports an identity where its reference belongs.
	ErrIdentityMaterial = errors.New("signingkey: KILN_SIGNING_IDENTITY holds an age identity, not a reference to one")
	// ErrIdentityExists reports a Store that would replace an identity.
	ErrIdentityExists = errors.New("signingkey: the keychain already holds an identity for this box")
	// ErrKeyMissing reports no encrypted key file at the commit.
	ErrKeyMissing = errors.New("signingkey: no encrypted signing key at the commit")
	// ErrNotAKey reports a decrypted file that is not a private key.
	ErrNotAKey = errors.New("signingkey: the decrypted file is not a private key")
	// ErrKeyNotPinned reports a key whose public half the operator did not pin
	// (KILN_SIGNING_KEY_FINGERPRINT): another repository's, or an old one.
	ErrKeyNotPinned = errors.New("signingkey: the decrypted key is not one this box pins")
)

// VarKeyFingerprint pins the public keys a box may sign with.
const VarKeyFingerprint = "KILN_SIGNING_KEY_FINGERPRINT"

var fingerprint = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ParseFingerprints reads KILN_SIGNING_KEY_FINGERPRINT: one or more
// comma-separated sha256:<hex> public-key fingerprints, as `kiln signing init`
// prints them. More than one is a rotation's overlap. Empty is nil.
func ParseFingerprints(v string) ([]string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	var out []string
	for _, f := range strings.Split(v, ",") {
		f = strings.ToLower(strings.TrimSpace(f))
		if !fingerprint.MatchString(f) {
			return nil, fmt.Errorf("signingkey: %s takes sha256:<64 hex digits>, comma-separated, as `kiln signing init` prints it", VarKeyFingerprint)
		}
		out = append(out, f)
	}
	return out, nil
}

var account = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// IsSopsRef reports whether a KILN_COSIGN_KEY value names a SOPS file.
func IsSopsRef(v string) bool { return strings.HasPrefix(strings.TrimSpace(v), Scheme) }

// PublicPath is where the repository key's public half is committed, beside
// its encrypted key at keyPath (ADR 0012).
func PublicPath(keyPath string) string { return path.Join(path.Dir(keyPath), "cosign.pub") }

// ParseKeyRef returns the repository-relative path a sops:// reference names.
// Absolute paths and paths that leave the repository are refused: the key is
// read from the commit, and only from inside it.
func ParseKeyRef(v string) (string, error) {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, Scheme) {
		return "", fmt.Errorf("signingkey: %q is not a %s reference", v, Scheme)
	}
	p := strings.TrimPrefix(v, Scheme)
	if p == "" || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("signingkey: %s takes a path relative to the repository root, e.g. %s%s", Scheme, Scheme, DefaultPath)
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("signingkey: %s path %q leaves the repository", Scheme, p)
	}
	return clean, nil
}

// ParseIdentityRef returns the keychain account a KILN_SIGNING_IDENTITY names.
//
// No error carries the value. An identity pasted where its reference belongs
// is refused wherever it sits in the value and in any case: as an account it
// would pass the syntax, and reach `security -a` argv, errors, the ledger, the
// plist and doctor's output (review S-4).
func ParseIdentityRef(v string) (string, error) {
	v = strings.TrimSpace(v)
	if HoldsIdentity(v) {
		return "", fmt.Errorf("%w; store it in the keychain item %s/<box> and set keychain:<box>", ErrIdentityMaterial, KeychainService)
	}
	acct, ok := strings.CutPrefix(v, identityPrefix)
	if !ok || !account.MatchString(acct) {
		return "", errors.New("signingkey: KILN_SIGNING_IDENTITY is not keychain:<box> (letters, digits, '.', '_', '-')")
	}
	return acct, nil
}

// HoldsIdentity reports whether v contains an age identity, in any case.
func HoldsIdentity(v string) bool {
	return strings.Contains(strings.ToUpper(v), "AGE-SECRET-KEY")
}

// IdentitySource produces the box's age identities.
type IdentitySource interface {
	// Identity reads and parses the identities. Only Open calls it, once per
	// publish.
	Identity(ctx context.Context) ([]age.Identity, error)
	// Present reports whether the identity is there without reading it.
	Present(ctx context.Context) error
}

// Keychain reads the identity from the macOS login keychain item
// KeychainService/Account.
//
// Through /usr/bin/security, which is therefore on the item's access list;
// see ADR 0012 finding S3 for what that means on a box whose builds run as
// the same user.
type Keychain struct {
	Runner  execx.Runner
	Account string
	// Security overrides SecurityPath, for tests that stand in a script for
	// the keychain. Empty is SecurityPath.
	Security string
	// Timeout overrides keychainTimeout, for tests.
	Timeout time.Duration
	// Deadline bounds each lookup at the timeout; nil is context.WithTimeout.
	// Tests pass one they expire by hand, so what they prove does not depend
	// on how fast the machine is (#296).
	Deadline func(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

func (k *Keychain) security() string {
	if k.Security != "" {
		return k.Security
	}
	return SecurityPath
}

func (k *Keychain) item() string { return KeychainService + "/" + k.Account }

// Identity reads the item. Its output goes into one buffer that is zeroed
// once age has parsed it; it never becomes a string kiln holds.
func (k *Keychain) Identity(ctx context.Context) ([]age.Identity, error) {
	var buf bytes.Buffer
	buf.Grow(4096)
	defer func() { sopsage.Zero(buf.Bytes()[:buf.Cap()]) }()

	if err := k.run(ctx, &buf, "-w"); err != nil {
		return nil, err
	}
	ids, err := age.ParseIdentities(bytes.NewReader(buf.Bytes()))
	if err != nil || len(ids) == 0 {
		// Not the parse error: it may quote the line.
		return nil, fmt.Errorf("%w: the item %s does not hold an age identity", ErrIdentityMissing, k.item())
	}
	return ids, nil
}

// Store writes identity into the item, through `security -i` on stdin so it
// never appears in an argv. It refuses to replace an existing identity unless
// replace is set: every key encrypted to the old one becomes unreadable.
//
// The item trusts /usr/bin/security, which is how Identity reads it
// unattended. That also lets every process of this user read it (ADR 0012,
// S3).
func (k *Keychain) Store(ctx context.Context, identity []byte, replace bool) error {
	if !replace {
		err := k.Present(ctx)
		if err == nil {
			return fmt.Errorf("%w: %s (pass --replace to discard it and every key encrypted to it)", ErrIdentityExists, k.item())
		}
		if !errors.Is(err, ErrIdentityMissing) {
			return err
		}
	}
	var line bytes.Buffer
	line.WriteString("add-generic-password ")
	if replace {
		line.WriteString("-U ")
	}
	fmt.Fprintf(&line, "-s %s -a %s -l kiln-signing-identity -T /usr/bin/security -w ", KeychainService, k.Account)
	line.Write(bytes.TrimSpace(identity))
	line.WriteByte('\n')
	defer func() { sopsage.Zero(line.Bytes()[:line.Cap()]) }()

	var discard bytes.Buffer
	if _, err := k.Runner.Run(ctx, execx.Cmd{
		Name: k.security(), Args: []string{"-i"}, Stdin: bytes.NewReader(line.Bytes()),
		Stdout: &discard, SensitiveStdout: true,
	}); err != nil {
		return fmt.Errorf("signingkey: store %s: %w", k.item(), err)
	}
	// security -i reports a failed command on its output, not always in its
	// exit status; the item being there is the answer.
	if err := k.Present(ctx); err != nil {
		return fmt.Errorf("signingkey: the keychain did not keep %s: %w", k.item(), err)
	}
	return nil
}

// Present looks the item up without -w, which returns its attributes only.
func (k *Keychain) Present(ctx context.Context) error {
	var discard bytes.Buffer
	return k.run(ctx, &discard)
}

func (k *Keychain) run(ctx context.Context, out *bytes.Buffer, extra ...string) error {
	timeout := k.Timeout
	if timeout == 0 {
		timeout = keychainTimeout
	}
	bound := k.Deadline
	if bound == nil {
		bound = context.WithTimeout
	}
	ctx, cancel := bound(ctx, timeout)
	defer cancel()

	args := append([]string{"find-generic-password", "-s", KeychainService, "-a", k.Account}, extra...)
	_, err := k.Runner.Run(ctx, execx.Cmd{
		Name: k.security(), Args: args,
		Stdout: out, SensitiveStdout: true,
	})
	if err == nil {
		return nil
	}
	if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w in %s reading %s: it is most likely showing a permission dialog; "+
			"answer it, or recreate the item with `kiln signing identity`", ErrIdentityBlocked, timeout, k.item())
	}
	if code, ok := execx.ExitCode(err); ok {
		if code == securityItemNotFound {
			return fmt.Errorf("%w: no item %s; create it with `kiln signing identity --box %s`",
				ErrIdentityMissing, k.item(), k.Account)
		}
		return fmt.Errorf("%w: %s (security exited %d); the item's access list does not let this binary read it",
			ErrIdentityRefused, k.item(), code)
	}
	return fmt.Errorf("signingkey: read %s: %w", k.item(), err)
}

// Source is a repository signing key: the SOPS file at Path in each commit,
// opened with Identity.
type Source struct {
	Runner   execx.Runner
	Path     string
	Identity IdentitySource
	// Fingerprints are the public keys this box may sign with
	// (KILN_SIGNING_KEY_FINGERPRINT). A decrypted key whose public half is
	// not among them is refused; none pinned refuses every key.
	Fingerprints []string
	// Warn, when set, is told about a file that opened but is encrypted to a
	// classic X25519 recipient (#272): it still signs, while it is moved, but
	// whoever copied the committed file can decrypt it once X25519 falls.
	Warn func(format string, args ...any)
}

// Check reports whether Open succeeds, by opening the key and zeroing it at
// once. A publish calls it before it builds, so everything Open can refuse
// (no identity, a file encrypted for another box, a MAC that does not
// authenticate, a plaintext that is not a key, a key the box does not pin) is
// found before anything is pushed, not after, when it would leave an unsigned
// image and a moved tag behind (review S-3).
func (s *Source) Check(ctx context.Context, repoDir, sha string) error {
	k, err := s.Open(ctx, repoDir, sha)
	if err != nil {
		return err
	}
	k.Close()
	return nil
}

// Open decrypts the key at the commit. The caller must Close it.
func (s *Source) Open(ctx context.Context, repoDir, sha string) (*Key, error) {
	doc, err := s.read(ctx, repoDir, sha)
	if err != nil {
		return nil, err
	}
	ids, err := s.Identity.Identity(ctx)
	if err != nil {
		return nil, err
	}
	plain, err := sopsage.Decrypt(doc, ids...)
	if err != nil {
		if errors.Is(err, sopsage.ErrNoMatchingIdentity) {
			return nil, fmt.Errorf("%s at %s: %w; this box's identity is %s",
				s.Path, short(sha), err, strings.Join(abbreviated(sopsage.Recipients(ids)), ", "))
		}
		return nil, fmt.Errorf("%s at %s: %w", s.Path, short(sha), err)
	}
	s.warnClassic(doc, sha)
	if !isPrivateKeyPEM(plain) {
		sopsage.Zero(plain)
		return nil, fmt.Errorf("%w: %s at %s", ErrNotAKey, s.Path, short(sha))
	}
	if err := s.pinned(plain); err != nil {
		sopsage.Zero(plain)
		return nil, fmt.Errorf("%s at %s: %w", s.Path, short(sha), err)
	}
	return &Key{pem: plain}, nil
}

// warnClassic tells Warn when doc is encrypted to any classic recipient.
func (s *Source) warnClassic(doc []byte, sha string) {
	if s.Warn == nil {
		return
	}
	if classic, err := sopsage.ClassicRecipients(doc); err == nil && len(classic) > 0 {
		s.Warn("%s at %s is encrypted to classic X25519 recipients (%s), which are not post-quantum: a copy of the "+
			"committed file can be decrypted once X25519 falls. Re-encrypt it to post-quantum recipients with "+
			"kiln signing reencrypt, then rotate the key (docs/signing-key-rotation.md, #272)",
			s.Path, short(sha), strings.Join(classic, ", "))
	}
}

// pinned derives the public key from the decrypted private key and checks
// its fingerprint against the pinned ones. The repository's file is only
// what the box identity can open; which key that is, is the operator's to
// say (review S-2).
func (s *Source) pinned(plain []byte) error {
	if len(s.Fingerprints) == 0 {
		return fmt.Errorf("%w: no public key is pinned; set %s to the fingerprint `kiln signing init` printed",
			ErrKeyNotPinned, VarKeyFingerprint)
	}
	priv, err := cosignkey.Decrypt(plain, nil)
	if err != nil {
		// Not the error: it describes the key's envelope.
		return fmt.Errorf("%w: it does not open as a cosign key with an empty password", ErrNotAKey)
	}
	// priv is not zeroed: Go offers no supported way to, and S11 accepts
	// that the GC may keep copies of what kiln held.
	pub, err := cosignkey.PublicPEM(priv)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotAKey, err)
	}
	fp, err := cosignkey.Fingerprint(pub)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotAKey, err)
	}
	if !slices.Contains(s.Fingerprints, fp) {
		return fmt.Errorf("%w: its public key is %s; %s pins %s",
			ErrKeyNotPinned, fp, VarKeyFingerprint, strings.Join(s.Fingerprints, ", "))
	}
	return nil
}

// blobID resolves Path at the commit to a regular file's blob. A symlink is a
// blob too, holding its target, and is refused rather than followed.
func (s *Source) blobID(ctx context.Context, repoDir, sha string) (string, error) {
	res, err := s.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"ls-tree", "-z", sha, "--", s.Path}, Dir: repoDir,
	})
	if err != nil {
		return "", fmt.Errorf("signingkey: look up %s at %s: %w", s.Path, short(sha), err)
	}
	entry, _, _ := strings.Cut(res.Stdout, "\x00")
	meta, name, ok := strings.Cut(entry, "\t")
	fields := strings.Fields(meta)
	if !ok || name != s.Path || len(fields) != 3 {
		return "", fmt.Errorf("%w: %s at %s; commit one with `kiln signing init`", ErrKeyMissing, s.Path, short(sha))
	}
	if fields[1] != "blob" || (fields[0] != "100644" && fields[0] != "100755") {
		return "", fmt.Errorf("%w: %s at %s is not a regular file (mode %s)", ErrKeyMissing, s.Path, short(sha), fields[0])
	}
	return fields[2], nil
}

func (s *Source) read(ctx context.Context, repoDir, sha string) ([]byte, error) {
	id, err := s.blobID(ctx, repoDir, sha)
	if err != nil {
		return nil, err
	}
	// The size first: a commit can put a file of any size here, and reading
	// it whole to find out would hold all of it in memory.
	size, err := s.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"cat-file", "-s", id}, Dir: repoDir,
	})
	if err != nil {
		return nil, fmt.Errorf("signingkey: size of %s at %s: %w", s.Path, short(sha), err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(size.Stdout))
	if err != nil {
		return nil, fmt.Errorf("signingkey: size of %s at %s: %q is not a size", s.Path, short(sha), strings.TrimSpace(size.Stdout))
	}
	if n > maxKeyFile {
		return nil, fmt.Errorf("%w: %s at %s is %d bytes, too large for a key", ErrKeyMissing, s.Path, short(sha), n)
	}
	res, err := s.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: []string{"cat-file", "blob", id}, Dir: repoDir,
	})
	if err != nil {
		return nil, fmt.Errorf("signingkey: read %s at %s: %w", s.Path, short(sha), err)
	}
	if len(res.Stdout) > maxKeyFile {
		return nil, fmt.Errorf("%w: %s at %s is %d bytes, too large for a key", ErrKeyMissing, s.Path, short(sha), len(res.Stdout))
	}
	return []byte(res.Stdout), nil
}

func isPrivateKeyPEM(b []byte) bool {
	if len(b) > maxPEM {
		return false
	}
	t := bytes.TrimSpace(b)
	first, _, _ := bytes.Cut(t, []byte("\n"))
	return bytes.HasPrefix(first, []byte("-----BEGIN ")) &&
		bytes.HasSuffix(first, []byte("PRIVATE KEY-----")) &&
		bytes.Contains(t, []byte("-----END "))
}

func abbreviated(rs []string) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		if len(r) > 72 {
			r = r[:40] + "…" + r[len(r)-12:]
		}
		out[i] = r
	}
	return out
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// Key is a decrypted repository key, held for one publish.
type Key struct {
	pem []byte
}

// Pipe returns the read end of a pipe holding the whole key, its write end
// already closed. Pass it as the child's ExtraFiles[0] with --key
// CosignKeyArg, and close it once the child has exited. One pipe per
// invocation: cosign reads it once, and a retry needs a new one.
func (k *Key) Pipe() (*os.File, error) {
	if k == nil || k.pem == nil {
		return nil, errors.New("signingkey: the key is closed")
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("signingkey: %w", err)
	}
	// maxPEM is well under a pipe's buffer, so this cannot block on a reader
	// that has not started yet.
	if _, err := w.Write(k.pem); err != nil {
		_ = r.Close()
		_ = w.Close()
		return nil, fmt.Errorf("signingkey: %w", err)
	}
	if err := w.Close(); err != nil {
		_ = r.Close()
		return nil, fmt.Errorf("signingkey: %w", err)
	}
	return r, nil
}

// Close zeroes the key. Safe to call more than once.
func (k *Key) Close() {
	if k == nil {
		return
	}
	sopsage.Zero(k.pem)
	k.pem = nil
}
