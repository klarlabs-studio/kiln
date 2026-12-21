package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"

	"go.klarlabs.de/kiln/internal/infrastructure/cosignkey"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/sopsage"
)

const signingUsage = `usage:
  kiln signing identity --box B [--replace]
      create the box's post-quantum age identity in the keychain item
      de.klarlabs.kiln.signing/B and print its public recipient
  kiln signing recipient --box B
      print the public recipient of the box's identity
  kiln signing init --box B [--dir D] [--recipient R]... [--rotate | --reencrypt]
      write D/.kiln/signing/cosign.key.sops.json (a new cosign key, encrypted to the
      box and to every --recipient) and D/.kiln/signing/cosign.pub, for a PR.
      --reencrypt keeps the key; with --recipient it encrypts to those recipients
      only, which is how a key moves to a new identity
  kiln signing reencrypt --box B [--dir D] [--recipient R]...
      keep the committed key and encrypt it again, under a fresh data key, to the
      box's own recipients or only to the --recipient ones
Every recipient must be post-quantum (age1pq1…): a key encrypted to a classic
X25519 one can be decrypted once X25519 falls (#272, docs/signing-key-rotation.md).
`

// pubPath is where init writes the public key, beside the encrypted one.
var pubPath = filepath.Join(filepath.Dir(signingkey.DefaultPath), "cosign.pub")

// runSigning dispatches `kiln signing <verb>` (ADR 0012).
//
// Nothing here prints, logs or writes key material: not the age identity,
// which goes from memory to the keychain on stdin; not the cosign private key,
// which goes from memory into a SOPS document. The output is public: the
// recipient, the public key's fingerprint and the paths written.
func runSigning(ctx context.Context, args []string, io IO) error {
	if len(args) == 0 {
		io.errf("%s", signingUsage)
		return wrapExit(ExitUsage, errors.New("kiln signing: name a subcommand"))
	}
	switch args[0] {
	case "identity":
		return runSigningIdentity(ctx, args[1:], io)
	case "recipient":
		return runSigningRecipient(ctx, args[1:], io)
	case "init":
		return runSigningInit(ctx, args[1:], io)
	case "reencrypt":
		return runSigningInit(ctx, append([]string{"--reencrypt"}, args[1:]...), io)
	default:
		io.errf("%s", signingUsage)
		return failWith(ExitUsage, "kiln signing: unknown subcommand %q", args[0])
	}
}

// securityBinary is the `security` the signing commands and doctor run: by
// absolute path, never a lookup on PATH, where a planted one would be handed
// the identity (review S-6). Tests point it at a stand-in.
var securityBinary = signingkey.SecurityPath

// keychainDeadline bounds each keychain lookup the signing commands and
// doctor make; nil is the real clock at signingkey's timeout. Tests that
// stand a script in for `security` set one that only the test can end: the
// script's speed is the machine's, not a keychain's (#296).
var keychainDeadline func(context.Context, time.Duration) (context.Context, context.CancelFunc)

func keychainFor(box string) (*signingkey.Keychain, error) {
	if _, err := signingkey.ParseIdentityRef("keychain:" + box); err != nil {
		// Not the value: it may be the identity itself (review S-4).
		return nil, wrapExit(ExitUsage, fmt.Errorf("kiln signing: --box: %w", err))
	}
	return &signingkey.Keychain{Runner: execx.NewSystem(), Account: box, Security: securityBinary, Deadline: keychainDeadline}, nil
}

func runSigningIdentity(ctx context.Context, args []string, io IO) error {
	fs := newFlagSet("signing identity", io)
	box := fs.String("box", "", "the box (keychain account) the identity is for")
	replace := fs.Bool("replace", false, "discard an existing identity; every key encrypted to it becomes unreadable")
	classic := fs.Bool("classic", false, "removed: kiln makes post-quantum identities only (#272)")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if *classic {
		return failWith(ExitUsage, "kiln signing identity: --classic is gone: an X25519 identity is not post-quantum, "+
			"and a key encrypted to it can be decrypted once X25519 falls (#272); kiln makes hybrid post-quantum "+
			"identities only, which sops 3.11 and later read")
	}
	kc, err := keychainFor(*box)
	if err != nil {
		return err
	}

	id, err := age.GenerateHybridIdentity()
	if err != nil {
		return err
	}
	secret, recipient := []byte(id.String()), id.Recipient().String()
	defer sopsage.Zero(secret)

	if err := kc.Store(ctx, secret, *replace); err != nil {
		return err
	}
	io.printf("stored a new age identity in the keychain item %s/%s\n", signingkey.KeychainService, *box)
	io.printf("recipient: %s\n", recipient)
	io.printf("next: kiln signing init --box %s, in the repository this box publishes\n", *box)
	return nil
}

func runSigningRecipient(ctx context.Context, args []string, io IO) error {
	fs := newFlagSet("signing recipient", io)
	box := fs.String("box", "", "the box (keychain account)")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}
	kc, err := keychainFor(*box)
	if err != nil {
		return err
	}
	ids, err := kc.Identity(ctx)
	if err != nil {
		return err
	}
	for _, r := range sopsage.Recipients(ids) {
		io.printf("%s\n", r)
	}
	return nil
}

// recipientList is a repeatable --recipient.
type recipientList []string

func (r *recipientList) String() string { return strings.Join(*r, ",") }

func (r *recipientList) Set(v string) error {
	*r = append(*r, strings.TrimSpace(v))
	return nil
}

func runSigningInit(ctx context.Context, args []string, io IO) error {
	fs := newFlagSet("signing init", io)
	box := fs.String("box", "", "the box whose identity can decrypt the key (keychain account)")
	dir := fs.String("dir", ".", "the repository")
	var extra recipientList
	fs.Var(&extra, "recipient", "another age recipient to encrypt to (repeatable)")
	rotate := fs.Bool("rotate", false, "replace an existing key with a new one (RollOps must list the new public key first)")
	reencrypt := fs.Bool("reencrypt", false, "keep the existing key and encrypt it to the given recipients")
	if err := fs.Parse(args); err != nil {
		return wrapExit(ExitUsage, err)
	}
	if *rotate && *reencrypt {
		return failWith(ExitUsage, "kiln signing init: --rotate makes a new key and --reencrypt keeps the old one; pick one")
	}

	k := initKey{dir: *dir, recipients: extra, reencrypt: *reencrypt, rotate: *rotate}
	if *box != "" {
		kc, err := keychainFor(*box)
		if err != nil {
			return err
		}
		ids, err := kc.Identity(ctx)
		if err != nil {
			return err
		}
		k.ids = ids
		if !*reencrypt || len(extra) == 0 {
			k.recipients = append(sopsage.Recipients(ids), k.recipients...)
		}
	}
	return k.run(io)
}

type initKey struct {
	dir        string
	ids        []age.Identity
	recipients []string
	rotate     bool
	reencrypt  bool
}

func (k initKey) run(io IO) error {
	if len(k.recipients) == 0 {
		return failWith(ExitUsage, "kiln signing init: nothing to encrypt to; give --box, --recipient, or both")
	}
	keyFile := filepath.Join(k.dir, filepath.FromSlash(signingkey.DefaultPath))
	pubFile := filepath.Join(k.dir, pubPath)

	plain, pub, err := k.material(keyFile)
	if err != nil {
		return err
	}
	defer sopsage.Zero(plain)

	doc, err := sopsage.Encrypt(plain, k.recipients, time.Now())
	if err != nil {
		return err
	}
	if err := k.selfCheck(doc, pub); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o750); err != nil {
		return err
	}
	if err := writeAtomic(keyFile, doc); err != nil {
		return err
	}
	// --reencrypt kept the committed key, so its cosign.pub stands as it is.
	if !k.reencrypt {
		if err := writeAtomic(pubFile, pub); err != nil {
			return err
		}
	}

	fp, err := cosignkey.Fingerprint(pub)
	if err != nil {
		return err
	}
	io.printf("wrote %s (encrypted to %d recipient(s))\n", signingkey.DefaultPath, len(k.recipients))
	io.printf("wrote %s\n", filepath.ToSlash(pubPath))
	io.printf("public key %s\n", fp)
	io.printf("next: commit both in a pull request; have RollOps list %s for this application "+
		"before the box signs with it; then set KILN_COSIGN_KEY=sops://%s and %s=%s on the box\n",
		filepath.ToSlash(pubPath), signingkey.DefaultPath, signingkey.VarKeyFingerprint, fp)
	return nil
}

// material is the cosign private key to encrypt and its public half: a new
// pair, or the existing one for --reencrypt.
func (k initKey) material(keyFile string) (plain, pub []byte, err error) {
	_, statErr := os.Stat(keyFile)
	exists := statErr == nil
	switch {
	case k.reencrypt:
		if !exists {
			return nil, nil, fmt.Errorf("kiln signing init: --reencrypt needs %s", signingkey.DefaultPath)
		}
		if len(k.ids) == 0 {
			return nil, nil, failWith(ExitUsage, "kiln signing init: --reencrypt needs --box, the identity that decrypts the key today")
		}
		doc, err := os.ReadFile(keyFile) //nolint:gosec // the operator's own repository
		if err != nil {
			return nil, nil, err
		}
		plain, err := sopsage.Decrypt(doc, k.ids...)
		if err != nil {
			return nil, nil, err
		}
		pub, err := publicOf(plain)
		if err == nil {
			err = k.isTheTrustedKey(pub)
		}
		if err != nil {
			sopsage.Zero(plain)
			return nil, nil, err
		}
		return plain, pub, nil
	case exists && !k.rotate:
		return nil, nil, fmt.Errorf("kiln signing init: %s exists; --rotate replaces it (after RollOps lists the new key), "+
			"--reencrypt re-encrypts it", signingkey.DefaultPath)
	default:
		return cosignkey.Generate()
	}
}

// isTheTrustedKey refuses, for --reencrypt, a key that is not the one already
// trusted: its public half must be the cosign.pub committed at HEAD, and the
// one KILN_SIGNING_KEY_FINGERPRINT pins when that is set. Re-encrypting keeps
// a key, so it must not adopt one a worktree or a commit swapped in (review
// S-5).
func (k initKey) isTheTrustedKey(pub []byte) error {
	res, err := execx.NewSystem().Run(context.Background(), execx.Cmd{
		Name: "git", Args: []string{"show", "HEAD:./" + filepath.ToSlash(pubPath)}, Dir: k.dir,
	})
	if err != nil {
		return fmt.Errorf("kiln signing init: --reencrypt keeps the key whose public half is committed; "+
			"no %s at HEAD: %w", filepath.ToSlash(pubPath), err)
	}
	fp, err := cosignkey.Fingerprint(pub)
	if err != nil {
		return err
	}
	committed, err := cosignkey.Fingerprint([]byte(res.Stdout))
	if err != nil || committed != fp {
		return fmt.Errorf("kiln signing init: the key in %s has public key %s, not the %s committed at HEAD (%s); "+
			"--reencrypt keeps the committed key and never adopts another", signingkey.DefaultPath, fp,
			filepath.ToSlash(pubPath), committed)
	}
	pins, err := signingkey.ParseFingerprints(os.Getenv(signingkey.VarKeyFingerprint))
	if err != nil {
		return err
	}
	if len(pins) > 0 && !slices.Contains(pins, fp) {
		return fmt.Errorf("kiln signing init: the key in %s has public key %s, which %s does not pin (%s)",
			signingkey.DefaultPath, fp, signingkey.VarKeyFingerprint, strings.Join(pins, ", "))
	}
	return nil
}

// selfCheck opens what is about to be written with the box's identity and
// confirms it is the key whose public half goes beside it. A file that would
// not decrypt on the box is caught here, not at the first tag.
func (k initKey) selfCheck(doc, pub []byte) error {
	if len(k.ids) == 0 {
		return nil
	}
	plain, err := sopsage.Decrypt(doc, k.ids...)
	if err != nil {
		if k.reencrypt {
			// Re-encrypted to other recipients only: this box is not meant to
			// open it any more.
			return nil
		}
		return fmt.Errorf("kiln signing init: the box cannot open what was written: %w", err)
	}
	defer sopsage.Zero(plain)
	got, err := publicOf(plain)
	if err != nil {
		return err
	}
	if string(got) != string(pub) {
		return errors.New("kiln signing init: the encrypted key does not match its public key")
	}
	return nil
}

func publicOf(privPEM []byte) ([]byte, error) {
	key, err := cosignkey.Decrypt(privPEM, nil)
	if err != nil {
		return nil, err
	}
	return cosignkey.PublicPEM(key)
}

// writeAtomic replaces path with data. Both files are public: the key is
// encrypted, so 0644 like the rest of the checkout.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".kiln-signing-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil { //nolint:gosec // public content, committed
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
