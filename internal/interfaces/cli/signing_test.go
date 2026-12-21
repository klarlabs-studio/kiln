package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"go.klarlabs.de/kiln/internal/infrastructure/cosignkey"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/sopsage"
)

// stubKeychain is a `security` that keeps items as files in a directory:
// `-i` with an add-generic-password line on stdin stores one, and
// find-generic-password reads one back (with -w) or reports it (without),
// exiting 44 when it is absent, as the real one does. The real keychain is
// never touched by a test.
const stubKeychain = `dir="$STUB_KEYCHAIN"
if [ "$1" = "-i" ]; then
  read -r line
  set -- $line
  acct=""; val=""
  while [ $# -gt 0 ]; do
    case "$1" in -a) acct=$2; shift;; -w) val=$2; shift;; esac; shift
  done
  printf '%s' "$val" > "$dir/$acct"
  exit 0
fi
acct=""; w=0
while [ $# -gt 0 ]; do
  case "$1" in -a) acct=$2; shift;; -w) w=1;; esac; shift
done
[ -f "$dir/$acct" ] || exit 44
if [ $w = 1 ]; then cat "$dir/$acct"; echo; fi
exit 0`

// withStubKeychain stands stubKeychain in for /usr/bin/security, by absolute
// path as kiln runs it, never through PATH.
func withStubKeychain(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("STUB_KEYCHAIN", dir)
	stub := filepath.Join(t.TempDir(), "security")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\n"+stubKeychain+"\n"), 0o700); err != nil { //nolint:gosec // test stub
		t.Fatal(err)
	}
	setSecurityBinary(t, stub)
	// A script is not a keychain behind a dialog: how long it takes to fork
	// is the machine's load, which the production deadline must not judge.
	// signingkey's own tests prove that deadline against a hung lookup.
	old := keychainDeadline
	keychainDeadline = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	}
	t.Cleanup(func() { keychainDeadline = old })
	return dir
}

func setSecurityBinary(t *testing.T, path string) {
	t.Helper()
	old := securityBinary
	securityBinary = path
	t.Cleanup(func() { securityBinary = old })
}

// A `security` earlier on PATH is never run (review S-6): it would be handed
// the identity on its stdin when stored, and on its stdout when read.
func TestSigningNeverRunsASecurityFromPath(t *testing.T) {
	repoWith(t, "")
	withStubKeychain(t)
	planted := filepath.Join(t.TempDir(), "planted-ran")
	fakeBin(t, "security", "touch "+planted+"; exit 0")

	if _, e, code := capture(t, "signing", "identity", "--box", "armada"); code != ExitOK {
		t.Fatal(e)
	}
	if _, e, code := capture(t, "signing", "recipient", "--box", "armada"); code != ExitOK {
		t.Fatal(e)
	}
	if _, err := os.Stat(planted); err == nil {
		t.Fatal("the security on PATH ran")
	}
	if securityBinary == signingkey.SecurityPath {
		t.Fatal("setup: the stand-in is not in place")
	}
	if got := (&signingkey.Keychain{}).Security; got != "" {
		t.Fatalf("a Keychain's default is %q; it should fall back to %s", got, signingkey.SecurityPath)
	}
}

// The signing commands build their Keychain with keychainDeadline, so the
// stand-in's deadline reaches them (#296). Without it, a slow fork of the
// stand-in under load reads as a keychain blocked on a dialog.
func TestTheStandInKeychainIsNotJudgedByTheProductionDeadline(t *testing.T) {
	withStubKeychain(t)
	k, err := keychainFor("armada")
	if err != nil {
		t.Fatal(err)
	}
	if k.Deadline == nil {
		t.Fatal("the stand-in keychain runs under the real 5 s deadline, which a loaded machine can miss")
	}
}

func storedIdentity(t *testing.T, keychain, box string) []age.Identity {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(keychain, box)) //nolint:gosec // test keychain
	if err != nil {
		t.Fatal(err)
	}
	ids, err := age.ParseIdentities(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return ids
}

// initPinned runs `kiln signing init --box box` and pins the public key it
// printed, as an operator sets KILN_SIGNING_KEY_FINGERPRINT from that line.
func initPinned(t *testing.T, box string) string {
	t.Helper()
	out, e, code := capture(t, "signing", "init", "--box", box)
	if code != ExitOK {
		t.Fatal(e)
	}
	_, rest, ok := strings.Cut(out, "public key ")
	fp, _, _ := strings.Cut(rest, "\n")
	if !ok || !strings.HasPrefix(fp, "sha256:") {
		t.Fatalf("init printed no fingerprint:\n%s", out)
	}
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", fp)
	return fp
}

// noMaterial fails if output carries an age identity or a private key.
func noMaterial(t *testing.T, outputs ...string) {
	t.Helper()
	for _, o := range outputs {
		if strings.Contains(o, "AGE-SECRET-KEY") || strings.Contains(o, "PRIVATE KEY") {
			t.Fatalf("key material in the output:\n%s", o)
		}
	}
}

func TestSigningIdentityStoresAndPrintsOnlyTheRecipient(t *testing.T) {
	repoWith(t, "")
	kc := withStubKeychain(t)

	out, errOut, code := capture(t, "signing", "identity", "--box", "armada")
	if code != ExitOK {
		t.Fatalf("code = %d: %s", code, errOut)
	}
	noMaterial(t, out, errOut)
	ids := storedIdentity(t, kc, "armada")
	if !strings.Contains(out, sopsage.Recipients(ids)[0]) {
		t.Fatalf("output does not name the stored identity's recipient:\n%s", out)
	}
	if !strings.HasPrefix(sopsage.Recipients(ids)[0], "age1pq1") {
		t.Error("the default identity should be age's post-quantum hybrid")
	}

	_, errOut, code = capture(t, "signing", "identity", "--box", "armada")
	if code == ExitOK || !strings.Contains(errOut, "--replace") {
		t.Fatalf("a second identity replaced the first silently (code %d): %s", code, errOut)
	}

	out, _, code = capture(t, "signing", "recipient", "--box", "armada")
	if code != ExitOK || strings.TrimSpace(out) != sopsage.Recipients(ids)[0] {
		t.Fatalf("recipient printed %q", out)
	}
}

func TestSigningInitWritesAKeyOnlyTheBoxOpens(t *testing.T) {
	repo := repoWith(t, "")
	kc := withStubKeychain(t)
	if _, e, code := capture(t, "signing", "identity", "--box", "armada"); code != ExitOK {
		t.Fatal(e)
	}

	out, errOut, code := capture(t, "signing", "init", "--box", "armada")
	if code != ExitOK {
		t.Fatalf("code = %d: %s", code, errOut)
	}
	noMaterial(t, out, errOut)

	doc, err := os.ReadFile(filepath.Join(repo.Dir, signingkey.DefaultPath))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(doc, []byte("SIGSTORE")) {
		t.Fatal("the committed file holds the key in clear")
	}
	plain, err := sopsage.Decrypt(doc, storedIdentity(t, kc, "armada")...)
	if err != nil {
		t.Fatalf("the box cannot open its key: %v", err)
	}
	key, err := cosignkey.Decrypt(plain, nil)
	if err != nil {
		t.Fatalf("not a cosign key with an empty password: %v", err)
	}
	pub, _ := cosignkey.PublicPEM(key)
	written, _ := os.ReadFile(filepath.Join(repo.Dir, ".kiln/signing/cosign.pub"))
	if !bytes.Equal(pub, written) {
		t.Fatal("cosign.pub is not the encrypted key's public half")
	}
	fp, _ := cosignkey.Fingerprint(written)
	if !strings.Contains(out, fp) {
		t.Errorf("output should carry the public key's fingerprint:\n%s", out)
	}

	// Another box's identity does not open it.
	stranger, _ := age.GenerateHybridIdentity()
	if _, err := sopsage.Decrypt(doc, stranger); err == nil {
		t.Fatal("an unrelated identity opened the key")
	}

	_, errOut, code = capture(t, "signing", "init", "--box", "armada")
	if code == ExitOK || !strings.Contains(errOut, "--rotate") {
		t.Fatalf("init replaced an existing key without --rotate (code %d): %s", code, errOut)
	}
	if _, e, code := capture(t, "signing", "init", "--box", "armada", "--rotate"); code != ExitOK {
		t.Fatal(e)
	}
	rotated, _ := os.ReadFile(filepath.Join(repo.Dir, ".kiln/signing/cosign.pub"))
	if bytes.Equal(rotated, written) {
		t.Fatal("--rotate kept the old key")
	}
}

func TestSigningInitReencryptMovesTheKeyToANewIdentity(t *testing.T) {
	repo := repoWith(t, "")
	kc := withStubKeychain(t)
	for _, box := range []string{"armada", "armada-2027"} {
		if _, e, code := capture(t, "signing", "identity", "--box", box); code != ExitOK {
			t.Fatal(e)
		}
	}
	if _, e, code := capture(t, "signing", "init", "--box", "armada"); code != ExitOK {
		t.Fatal(e)
	}
	repo.Git("add", "-A")
	repo.Git("commit", "-q", "-m", "signing key")
	before, _ := os.ReadFile(filepath.Join(repo.Dir, ".kiln/signing/cosign.pub"))
	next := sopsage.Recipients(storedIdentity(t, kc, "armada-2027"))[0]

	out, errOut, code := capture(t, "signing", "init", "--box", "armada", "--reencrypt", "--recipient", next)
	if code != ExitOK {
		t.Fatalf("code = %d: %s", code, errOut)
	}
	noMaterial(t, out, errOut)
	after, _ := os.ReadFile(filepath.Join(repo.Dir, ".kiln/signing/cosign.pub"))
	if !bytes.Equal(before, after) {
		t.Fatal("--reencrypt changed the key")
	}
	doc, _ := os.ReadFile(filepath.Join(repo.Dir, signingkey.DefaultPath))
	if _, err := sopsage.Decrypt(doc, storedIdentity(t, kc, "armada-2027")...); err != nil {
		t.Fatalf("the new identity cannot open it: %v", err)
	}
	if _, err := sopsage.Decrypt(doc, storedIdentity(t, kc, "armada")...); err == nil {
		t.Fatal("the old identity still opens it")
	}
}

// --reencrypt keeps the key, so the key it finds must be the one already
// committed and trusted: it used to adopt whatever key sat in the worktree
// and rewrite cosign.pub to match (review S-5). It refuses a key whose public
// half is not the cosign.pub committed at HEAD, or not the pinned one, and
// never rewrites cosign.pub.
func TestSigningInitReencryptKeepsOnlyTheCommittedKey(t *testing.T) {
	repo := repoWith(t, "")
	kc := withStubKeychain(t)
	for _, box := range []string{"armada", "armada-2027"} {
		if _, e, code := capture(t, "signing", "identity", "--box", box); code != ExitOK {
			t.Fatal(e)
		}
	}
	next := sopsage.Recipients(storedIdentity(t, kc, "armada-2027"))[0]
	keyFile := filepath.Join(repo.Dir, signingkey.DefaultPath)
	pubFile := filepath.Join(repo.Dir, ".kiln/signing/cosign.pub")
	reencrypt := func() int {
		_, _, code := capture(t, "signing", "init", "--box", "armada", "--reencrypt", "--recipient", next)
		return code
	}

	// Nothing committed: nothing to say which key is the right one.
	fp := initPinned(t, "armada")
	if reencrypt() == ExitOK {
		t.Fatal("re-encrypted a key with no committed cosign.pub")
	}
	repo.Git("add", "-A")
	repo.Git("commit", "-q", "-m", "signing key")

	// Another key in the worktree, the committed cosign.pub left as it was.
	if _, e, code := capture(t, "signing", "init", "--box", "armada", "--rotate"); code != ExitOK {
		t.Fatal(e)
	}
	repo.Git("checkout", "--", ".kiln/signing/cosign.pub")
	swapped, _ := os.ReadFile(keyFile)
	pub, _ := os.ReadFile(pubFile)
	if reencrypt() == ExitOK {
		t.Fatal("re-encrypted a key that is not the committed one")
	}
	if got, _ := os.ReadFile(keyFile); !bytes.Equal(got, swapped) {
		t.Error("a refused --reencrypt rewrote the key file")
	}
	if got, _ := os.ReadFile(pubFile); !bytes.Equal(got, pub) {
		t.Error("a refused --reencrypt rewrote cosign.pub")
	}

	// A commit that replaced both: the pin still names the old key.
	if _, e, code := capture(t, "signing", "init", "--box", "armada", "--rotate"); code != ExitOK {
		t.Fatal(e)
	}
	repo.Git("add", "-A")
	repo.Git("commit", "-q", "-m", "a key of the committer's")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", fp)
	if reencrypt() == ExitOK {
		t.Fatal("re-encrypted a key the box does not pin")
	}
}

func TestSigningInitNeedsSomeoneToEncryptTo(t *testing.T) {
	repoWith(t, "")
	withStubKeychain(t)
	if _, _, code := capture(t, "signing", "init"); code != ExitUsage {
		t.Fatalf("code = %d", code)
	}
	if _, _, code := capture(t, "signing", "init", "--box", "nobody"); code == ExitOK {
		t.Fatal("encrypted for a box with no identity")
	}
}

func TestDoctorChecksARepositoryKey(t *testing.T) {
	repo := repoWith(t, publishingPipeline)
	withStubKeychain(t)
	t.Setenv("KILN_COSIGN_KEY", "sops://"+signingkey.DefaultPath)
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:armada")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", "sha256:"+strings.Repeat("0", 64))
	t.Setenv("KUBECONFIG", "")
	stubTool(t, "docker")
	stubTool(t, "cosign")

	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "repository key: sops://") || !strings.Contains(out, "FAIL  repository key: ") {
		t.Fatalf("doctor should fail a repository key with no identity and no file:\n%s", out)
	}

	if _, e, code := capture(t, "signing", "identity", "--box", "armada"); code != ExitOK {
		t.Fatal(e)
	}
	fp := initPinned(t, "armada")
	repo.Git("add", "-A")
	repo.Git("commit", "-q", "-m", "signing key")

	out, _, _ = capture(t, "doctor")
	// No remote here: doctor falls back to HEAD and says why.
	if !strings.Contains(out, "the key at HEAD (origin could not be asked for refs/heads/main) opens with the identity item and is pinned ("+fp+")") {
		t.Fatalf("doctor did not confirm the key:\n%s", out)
	}
	noMaterial(t, out)
}

// A box's checkout does not follow its watched branch: kiln fetches into the
// remote-tracking ref and builds worktrees, and nothing moves HEAD (ADR 0009).
// So the key PR, once merged, is on origin/main and not at the checkout's
// HEAD, and the next push or tag on main is built from the former. Doctor
// checks there, and falls back to HEAD only when the branch was never fetched.
func TestDoctorChecksTheKeyOnTheWatchedBranchNotTheStaleCheckout(t *testing.T) {
	repo := repoWith(t, publishingPipeline)
	withStubKeychain(t)
	t.Setenv("KILN_COSIGN_KEY", "sops://"+signingkey.DefaultPath)
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:armada")
	t.Setenv("KUBECONFIG", "")
	stubTool(t, "docker")
	stubTool(t, "cosign")

	if _, e, code := capture(t, "signing", "identity", "--box", "armada"); code != ExitOK {
		t.Fatal(e)
	}
	initPinned(t, "armada")
	before := repo.Head()
	repo.Git("add", "-A")
	repo.Git("commit", "-q", "-m", "signing key")
	keyed := repo.Head()
	// The key PR is merged on the remote; the checkout stays a commit behind.
	remote := filepath.Join(t.TempDir(), "remote.git")
	repo.Git("clone", "-q", "--bare", repo.Dir, remote)
	repo.Git("remote", "add", "origin", remote)
	t.Setenv("KILN_REMOTE_URL", remote)
	repo.Git("reset", "-q", "--hard", before)

	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "the key at refs/heads/main on origin opens with the identity item") {
		t.Fatalf("doctor should find the key on the watched branch:\n%s", out)
	}

	// The other way round: on the checkout only, not on the remote's main.
	gitIn(t, remote, "update-ref", "refs/heads/main", before)
	repo.Git("reset", "-q", "--hard", keyed)
	out, _, _ = capture(t, "doctor")
	if !strings.Contains(out, "FAIL  repository key: ") || !strings.Contains(out, "refs/heads/main on origin") {
		t.Fatalf("doctor should fail a key that is not on the watched branch:\n%s", out)
	}

	// #220: an untrusted run pointed refs/remotes/origin/main at the keyed
	// commit. doctor asks the remote, which does not have it.
	repo.Git("update-ref", "refs/remotes/origin/main", keyed)
	out, _, _ = capture(t, "doctor")
	if !strings.Contains(out, "FAIL  repository key: ") {
		t.Fatalf("a rewritten origin/main made the key look merged:\n%s", out)
	}
}

// gitIn runs git in dir, for a repository no gittest.Repo stands for.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) //nolint:gosec // test helper
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// Since #225 a box's runs get KUBECONFIG=/dev/null unless it opted into one
// kubeconfig (KILN_KUBECONFIG), and that one reaches every push and tag build
// step. doctor flags the opt-in on a publishing box, and the k8s:// signer
// that needs it; an exported KUBECONFIG is no longer what runs get.
func TestDoctorWarnsAboutAClusterCredentialOnABox(t *testing.T) {
	repoWith(t, publishingPipeline)
	kubeconfig := filepath.Join(t.TempDir(), "kiln-signer.config")
	if err := os.WriteFile(kubeconfig, []byte("apiVersion: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KILN_KUBECONFIG", kubeconfig)
	t.Setenv("KUBECONFIG", "")
	t.Setenv("KILN_COSIGN_KEY", "k8s://signing/cosign-key")
	stubTool(t, "docker")
	stubTool(t, "cosign")

	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "KILN_KUBECONFIG names "+kubeconfig) {
		t.Errorf("doctor should flag the opted-in kubeconfig:\n%s", out)
	}
	if !strings.Contains(out, "k8s:// needs a cluster credential on this box") {
		t.Errorf("doctor should flag the k8s:// key's cluster credential:\n%s", out)
	}

	t.Setenv("KILN_KUBECONFIG", "")
	t.Setenv("KUBECONFIG", kubeconfig)
	out, _, _ = capture(t, "doctor")
	if strings.Contains(out, "names "+kubeconfig) {
		t.Errorf("an exported KUBECONFIG is not what runs get (#225):\n%s", out)
	}
}

// An age identity in the box's environment reaches every push and tag build
// step, which inherit kiln's environment unscrubbed. On a box that signs with
// a repository key that is the identity the keychain item exists to hold
// (ADR 0012), so doctor fails; elsewhere it warns. The value is never echoed.
func TestDoctorFlagsAnAgeIdentityInTheEnvironment(t *testing.T) {
	repoWith(t, publishingPipeline)
	withStubKeychain(t)
	stubTool(t, "docker")
	stubTool(t, "cosign")
	t.Setenv("KUBECONFIG", "")
	// Built from parts, so a scanner reading the source sees no key (#156).
	t.Setenv("SOPS_AGE_KEY", "AGE-SECRET-"+"KEY-1"+strings.Repeat("Q", 58))
	t.Setenv("SOPS_AGE_KEY_FILE", "")

	t.Setenv("KILN_COSIGN_KEY", "sops://"+signingkey.DefaultPath)
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:armada")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", "sha256:"+strings.Repeat("0", 64))
	out, _, _ := capture(t, "doctor")
	if !strings.Contains(out, "FAIL  SOPS_AGE_KEY is set") {
		t.Errorf("doctor should fail an age identity in a repository-key box's environment:\n%s", out)
	}
	if strings.Contains(out, "SOPS_AGE_KEY_FILE is set") {
		t.Errorf("an empty variable is not set:\n%s", out)
	}
	noMaterial(t, out)

	t.Setenv("KILN_COSIGN_KEY", "cosign.key")
	t.Setenv("KILN_SIGNING_IDENTITY", "")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", "")
	t.Setenv("COSIGN_PASSWORD", "")
	out, _, _ = capture(t, "doctor")
	if !strings.Contains(out, "warn  SOPS_AGE_KEY is set") {
		t.Errorf("doctor should warn about an age identity on any publishing box:\n%s", out)
	}
	noMaterial(t, out)
}

// The command is `kiln signing init`; keygen was its draft name and is not
// kept as an alias.
func TestSigningKeygenIsNotACommand(t *testing.T) {
	repoWith(t, "")
	withStubKeychain(t)
	if _, _, code := capture(t, "signing", "keygen", "--box", "armada"); code != ExitUsage {
		t.Fatalf("code = %d, want usage", code)
	}
}

// sops reads an identity from its default key file when no variable names
// one: ~/Library/Application Support/sops/age/keys.txt on macOS,
// $XDG_CONFIG_HOME/sops/age/keys.txt (or ~/.config/sops/age/keys.txt)
// elsewhere. A file there is an age identity on disk, which a repository-key
// box must not have; doctor names the file and never reads it (review nit).
func TestDoctorFlagsSopsDefaultKeyFile(t *testing.T) {
	repoWith(t, publishingPipeline)
	withStubKeychain(t)
	stubTool(t, "docker")
	stubTool(t, "cosign")
	t.Setenv("KUBECONFIG", "")
	home, xdg := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("KILN_COSIGN_KEY", "sops://"+signingkey.DefaultPath)
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:armada")
	t.Setenv("KILN_SIGNING_KEY_FINGERPRINT", "sha256:"+strings.Repeat("0", 64))

	out, _, _ := capture(t, "doctor")
	if strings.Contains(out, "keys.txt") {
		t.Fatalf("no key file, yet doctor names one:\n%s", out)
	}

	secret := "AGE-SECRET-" + "KEY-1" + strings.Repeat("Q", 58)
	for _, file := range []string{
		filepath.Join(home, "Library", "Application Support", "sops", "age", "keys.txt"),
		filepath.Join(home, ".config", "sops", "age", "keys.txt"),
		filepath.Join(xdg, "sops", "age", "keys.txt"),
	} {
		t.Run(filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(file)))), func(t *testing.T) {
			if strings.HasPrefix(file, xdg) {
				t.Setenv("XDG_CONFIG_HOME", xdg)
			}
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(secret+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Remove(file) }()
			out, _, _ := capture(t, "doctor")
			if !strings.Contains(out, "FAIL  "+file) {
				t.Errorf("doctor should fail sops's key file %s on a repository-key box:\n%s", file, out)
			}
			noMaterial(t, out)
		})
	}
}
