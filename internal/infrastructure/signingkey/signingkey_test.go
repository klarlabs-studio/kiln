package signingkey

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/cosignkey"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/sopsage"
)

// pemLabel is a cosign private key's PEM type. Built from parts: a literal
// key header reads as a committed key to a scanner (#156).
const pemLabel = "ENCRYPTED SIGSTORE " + "PRIVATE KEY"

// testPEM is a real cosign private key, made when the tests start and never
// committed, and testFP its public key's fingerprint, which a Source pins.
var testPEM, testFP = generated()

func generated() (string, string) {
	priv, pub, err := cosignkey.Generate()
	if err != nil {
		panic(err)
	}
	fp, err := cosignkey.Fingerprint(pub)
	if err != nil {
		panic(err)
	}
	return string(priv), fp
}

func TestParseKeyRef(t *testing.T) {
	good := map[string]string{
		"sops://.kiln/signing/cosign.key.sops.json": ".kiln/signing/cosign.key.sops.json",
		"sops://key.json":   "key.json",
		"sops://a/./b.json": "a/b.json",
	}
	for in, want := range good {
		got, err := ParseKeyRef(in)
		if err != nil || got != want {
			t.Errorf("ParseKeyRef(%q) = (%q, %v), want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{
		"sops://", "sops:///etc/key.json", "sops://../other/key.json", "sops://a/../../b",
		"k8s://signing/cosign-key", "cosign.key", "",
	} {
		if _, err := ParseKeyRef(bad); err == nil {
			t.Errorf("ParseKeyRef(%q) accepted", bad)
		}
	}
	if !IsSopsRef("sops://x") || IsSopsRef("k8s://signing/cosign-key") {
		t.Error("IsSopsRef misclassifies")
	}
}

func TestParseIdentityRef(t *testing.T) {
	got, err := ParseIdentityRef("keychain:armada")
	if err != nil || got != "armada" {
		t.Fatalf("ParseIdentityRef = (%q, %v)", got, err)
	}
	for _, bad := range []string{"", "keychain:", "keychain:a b", "keychain:../x", "file:/id.txt", "armada"} {
		if _, err := ParseIdentityRef(bad); err == nil {
			t.Errorf("ParseIdentityRef(%q) accepted", bad)
		}
	}
	// An identity pasted where its reference belongs is refused without the
	// value in the error: the error would otherwise be the leak.
	_, err = ParseIdentityRef("AGE-SECRET-" + "KEY-1" + strings.Repeat("Q", 41))
	if !errors.Is(err, ErrIdentityMaterial) {
		t.Fatalf("err = %v, want ErrIdentityMaterial", err)
	}
	if strings.Contains(err.Error(), "QQQQ") {
		t.Fatalf("error echoes the value: %v", err)
	}
}

func TestKeychainReadsTheNamedItemPrivately(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	f := execx.NewFake().On(SecurityPath+" find-generic-password", execx.Response{Stdout: id.String() + "\n"})
	got, err := (&Keychain{Runner: f, Account: "armada"}).Identity(t.Context())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d identities", len(got))
	}
	c := f.Find(SecurityPath)
	want := []string{"find-generic-password", "-s", KeychainService, "-a", "armada", "-w"}
	if !equal(c.Args, want) {
		t.Errorf("args = %v, want %v", c.Args, want)
	}
	if !c.SensitiveStdout {
		t.Error("the identity was read with its output captured into the result")
	}
}

func TestKeychainFailuresAreNamedAndClosed(t *testing.T) {
	cases := []struct {
		name string
		resp execx.Response
		want error
	}{
		{"no item", execx.Response{ExitCode: 44}, ErrIdentityMissing},
		{"refused", execx.Response{ExitCode: 51}, ErrIdentityRefused},
		{"not an identity", execx.Response{Stdout: "hunter2\n"}, ErrIdentityMissing},
		{"blocked on a dialog", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
			return execx.Result{}, context.DeadlineExceeded
		}}, ErrIdentityBlocked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := execx.NewFake().On(SecurityPath, tc.resp)
			k := &Keychain{Runner: f, Account: "armada"}
			_, err := k.Identity(t.Context())
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if !strings.Contains(err.Error(), "armada") || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("error should name the account and nothing it read: %v", err)
			}
		})
	}
}

func TestKeychainPresenceNeverReadsTheSecret(t *testing.T) {
	f := execx.NewFake()
	if err := (&Keychain{Runner: f, Account: "armada"}).Present(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Calls() {
		for _, a := range c.Args {
			if a == "-w" || a == "-g" {
				t.Fatalf("presence check asked for the secret: %v", c.Args)
			}
		}
	}
	f = execx.NewFake().On(SecurityPath, execx.Response{ExitCode: 44})
	if err := (&Keychain{Runner: f, Account: "armada"}).Present(t.Context()); !errors.Is(err, ErrIdentityMissing) {
		t.Fatalf("err = %v", err)
	}
}

// memIdentity is an identity source that counts reads, for the tests that
// assert when the identity is, and isn't, touched.
type memIdentity struct {
	ids   []age.Identity
	err   error
	reads int
}

func (m *memIdentity) Identity(context.Context) ([]age.Identity, error) {
	m.reads++
	return m.ids, m.err
}

func (m *memIdentity) Present(context.Context) error { return m.err }

func newIdentity(t *testing.T) (*memIdentity, string) {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return &memIdentity{ids: []age.Identity{id}}, id.Recipient().String()
}

func encrypted(t *testing.T, plain, recipient string) string {
	t.Helper()
	doc, err := sopsage.Encrypt([]byte(plain), []string{recipient}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return string(doc)
}

const keyPath = ".kiln/signing/cosign.key.sops.json"

func TestOpenDecryptsTheKeyAtTheCommit(t *testing.T) {
	ids, recipient := newIdentity(t)
	repo := gittest.New(t)
	head := repo.Commit("key", keyPath, encrypted(t, testPEM, recipient))
	// The worktree changing after the commit must not matter: the key is read
	// from the object store, at the commit being published.
	repo.Write(keyPath, "swapped by a build step")

	s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: ids, Fingerprints: []string{testFP}}
	key, err := s.Open(t.Context(), repo.Dir, head)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer key.Close()

	r, err := key.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	_ = r.Close()
	if string(got) != testPEM {
		t.Fatal("the pipe does not carry the decrypted key")
	}
}

func TestEachPipeCarriesTheKeyOnce(t *testing.T) {
	k := &Key{pem: []byte(testPEM)}
	for range 2 {
		r, err := k.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(r)
		_ = r.Close()
		if string(got) != testPEM {
			t.Fatal("a second invocation got a different key")
		}
	}
}

func TestCloseZeroesTheKey(t *testing.T) {
	k := &Key{pem: []byte(testPEM)}
	alias := k.pem
	k.Close()
	if !bytes.Equal(alias, make([]byte, len(alias))) {
		t.Fatal("the key's bytes survive Close")
	}
	if _, err := k.Pipe(); err == nil {
		t.Fatal("a closed key still opens a pipe")
	}
	k.Close() // twice is harmless
}

func TestOpenFailsClosed(t *testing.T) {
	ids, recipient := newIdentity(t)
	other, _ := newIdentity(t)

	cases := []struct {
		name     string
		setup    func(r *gittest.Repo) string
		identity *memIdentity
		want     error
	}{
		{"no file at the commit", func(r *gittest.Repo) string {
			return r.Commit("nothing", "README", "x")
		}, ids, ErrKeyMissing},
		{"a symlink, not a file", func(r *gittest.Repo) string {
			target := filepath.Join(r.Dir, "elsewhere.json")
			if err := os.WriteFile(target, []byte(encrypted(t, testPEM, recipient)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(r.Dir, ".kiln/signing"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(r.Dir, keyPath)); err != nil {
				t.Fatal(err)
			}
			r.Git("add", "-A")
			r.Git("commit", "-q", "-m", "link")
			return r.Head()
		}, ids, ErrKeyMissing},
		{"encrypted for another box", func(r *gittest.Repo) string {
			return r.Commit("key", keyPath, encrypted(t, testPEM, recipient))
		}, other, sopsage.ErrNoMatchingIdentity},
		{"not a private key", func(r *gittest.Repo) string {
			return r.Commit("key", keyPath, encrypted(t, "hunter2-not-a-key\n", recipient))
		}, ids, ErrNotAKey},
		{"identity missing", func(r *gittest.Repo) string {
			return r.Commit("key", keyPath, encrypted(t, testPEM, recipient))
		}, &memIdentity{err: ErrIdentityMissing}, ErrIdentityMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := gittest.New(t)
			sha := tc.setup(repo)
			s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: tc.identity, Fingerprints: []string{testFP}}
			key, err := s.Open(t.Context(), repo.Dir, sha)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if key != nil {
				t.Fatal("a failed open returned a key")
			}
			if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "SIGSTORE") {
				t.Fatalf("error carries plaintext: %v", err)
			}
		})
	}
}

func TestAWrongIdentityIsNamedByItsPublicRecipient(t *testing.T) {
	_, recipient := newIdentity(t)
	other, otherRecipient := newIdentity(t)
	repo := gittest.New(t)
	sha := repo.Commit("key", keyPath, encrypted(t, testPEM, recipient))
	_, err := (&Source{Runner: execx.NewSystem(), Path: keyPath, Identity: other, Fingerprints: []string{testFP}}).Open(t.Context(), repo.Dir, sha)
	// A post-quantum recipient is long; the error abbreviates it, keeping
	// its head and tail, which is how an operator matches it.
	names := func(r string) bool {
		return strings.Contains(err.Error(), r[:40]) && strings.Contains(err.Error(), r[len(r)-12:])
	}
	if err == nil || !names(otherRecipient) || !names(recipient) {
		t.Fatalf("error should name both recipients: %v", err)
	}
}

// Check finds everything Open would refuse, and holds nothing afterwards
// (review S-3): the publish calls it before the build.
func TestCheckFindsWhatOpenWouldRefuse(t *testing.T) {
	ids, recipient := newIdentity(t)
	other, _ := newIdentity(t)
	otherPEM, _ := generated()
	repo := gittest.New(t)
	good := repo.Commit("key", keyPath, encrypted(t, testPEM, recipient))
	s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: ids, Fingerprints: []string{testFP}}
	if err := s.Check(t.Context(), repo.Dir, good); err != nil {
		t.Fatalf("Check: %v", err)
	}

	for name, tc := range map[string]struct {
		sha  string
		ids  *memIdentity
		want error
	}{
		"another box's file": {good, other, sopsage.ErrNoMatchingIdentity},
		"not a key":          {repo.Commit("not a key", keyPath, encrypted(t, "hunter2\n", recipient)), ids, ErrNotAKey},
		"an unpinned key":    {repo.Commit("other key", keyPath, encrypted(t, otherPEM, recipient)), ids, ErrKeyNotPinned},
		"no identity":        {good, &memIdentity{err: ErrIdentityMissing}, ErrIdentityMissing},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: tc.ids, Fingerprints: []string{testFP}}
			if err := s.Check(t.Context(), repo.Dir, tc.sha); !errors.Is(err, tc.want) {
				t.Fatalf("Check: err = %v, want %v", err, tc.want)
			}
		})
	}

	repo.Git("rm", "-q", keyPath)
	repo.Git("commit", "-q", "-m", "drop key")
	if err := s.Check(t.Context(), repo.Dir, repo.Head()); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("Check on a commit without the key: %v", err)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A replace ref (`git replace <blob> <other>`) makes ls-tree and cat-file
// answer with another object, and a build step can write one into the box
// clone's .git. kiln reads the key with replace refs off, so the commit's own
// blob is what it opens (review S-1).
func TestAReplaceRefDoesNotSwapTheKey(t *testing.T) {
	ids, recipient := newIdentity(t)
	repo := gittest.New(t)
	head := repo.Commit("key", keyPath, encrypted(t, testPEM, recipient))
	good := strings.TrimSpace(repo.Git("rev-parse", head+":"+keyPath))

	repo.Write("evil.json", encrypted(t, "-----BEGIN "+pemLabel+"-----\nRVZJTA==\n-----END "+pemLabel+"-----\n", recipient))
	evil := strings.TrimSpace(repo.Git("hash-object", "-w", "evil.json"))
	repo.Git("replace", good, evil)
	if got := repo.Git("cat-file", "blob", good); !strings.Contains(got, "ENC[") || got == "" {
		t.Fatalf("setup: plain git should follow the replace ref")
	}

	s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: ids, Fingerprints: []string{testFP}}
	key, err := s.Open(t.Context(), repo.Dir, head)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer key.Close()
	r, err := key.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r)
	_ = r.Close()
	if string(got) != testPEM {
		t.Fatal("Open followed the replace ref to another key")
	}
}

// An identity behind the keychain: prefix used to pass the account syntax,
// and then reached `security -a` argv, errors, the ledger, the plist and
// doctor output (review S-4). Anything holding AGE-SECRET-KEY, in any case
// and anywhere in the value, is refused. No error echoes the value at all.
func TestAnIdentityIsNeverAcceptedOrEchoedAsAReference(t *testing.T) {
	secret := "AGE-SECRET-" + "KEY-1" + strings.Repeat("Q", 58)
	for _, v := range []string{
		"keychain:" + secret,
		"keychain:" + strings.ToLower(secret),
		"keychain:box-" + secret,
		" " + secret + " ",
	} {
		_, err := ParseIdentityRef(v)
		if !errors.Is(err, ErrIdentityMaterial) {
			t.Errorf("ParseIdentityRef(<secret>) err = %v, want ErrIdentityMaterial", err)
		}
		if err != nil && strings.Contains(strings.ToUpper(err.Error()), "QQQQ") {
			t.Errorf("error echoes the value: %v", err)
		}
	}
	for _, v := range []string{"file:/QQQQ", "keychain:QQQQ QQQQ", "QQQQ"} {
		_, err := ParseIdentityRef(v)
		if err == nil || strings.Contains(err.Error(), "QQQQ") {
			t.Errorf("ParseIdentityRef: err = %v; want a refusal that does not echo the value", err)
		}
	}
}

// The identity is read, stored and looked up by /usr/bin/security, never by
// whatever `security` comes first on PATH: a planted one would be handed the
// identity on its stdout or stdin (review S-6).
func TestTheKeychainIsReachedOnlyThroughUsrBinSecurity(t *testing.T) {
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	f := execx.NewFake().On(SecurityPath, execx.Response{Stdout: id.String() + "\n"})
	k := &Keychain{Runner: f, Account: "armada"}
	if _, err := k.Identity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := k.Present(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := k.Store(t.Context(), []byte(id.String()), true); err != nil {
		t.Fatal(err)
	}
	if !f.Ran(SecurityPath + " -i") {
		t.Errorf("Store did not run /usr/bin/security -i:\n%s", f.Transcript())
	}
	for _, c := range f.Calls() {
		if c.Name != "/usr/bin/security" {
			t.Errorf("ran %q, want /usr/bin/security", c.Name)
		}
	}
	if len(f.Calls()) < 2 {
		t.Fatalf("calls = %v", f.Lines())
	}
}

// Any key the box identity opens used to be signed with: another
// repository's, or an old one from this repository's history (review S-2).
// The operator pins the public key's fingerprint; Open derives the public key
// from what it decrypted and refuses one it does not pin.
func TestOpenSignsOnlyWithAPinnedKey(t *testing.T) {
	ids, recipient := newIdentity(t)
	otherPEM, otherFP := generated()
	repo := gittest.New(t)
	foreign := repo.Commit("another repository's key", keyPath, encrypted(t, otherPEM, recipient))

	s := &Source{Runner: execx.NewSystem(), Path: keyPath, Identity: ids, Fingerprints: []string{testFP}}
	key, err := s.Open(t.Context(), repo.Dir, foreign)
	if !errors.Is(err, ErrKeyNotPinned) || key != nil {
		t.Fatalf("err = %v, want ErrKeyNotPinned", err)
	}
	if !strings.Contains(err.Error(), otherFP) || !strings.Contains(err.Error(), testFP) {
		t.Errorf("the refusal should name the key's fingerprint and the pinned one: %v", err)
	}
	if strings.Contains(err.Error(), "SIGSTORE") {
		t.Errorf("the refusal carries key material: %v", err)
	}

	// Rotation overlap: either pinned key opens.
	s.Fingerprints = []string{testFP, otherFP}
	key, err = s.Open(t.Context(), repo.Dir, foreign)
	if err != nil {
		t.Fatalf("a pinned key was refused: %v", err)
	}
	key.Close()

	// Nothing pinned is a refusal, never "any key".
	s.Fingerprints = nil
	if _, err := s.Open(t.Context(), repo.Dir, foreign); !errors.Is(err, ErrKeyNotPinned) {
		t.Fatalf("an unpinned source opened a key: %v", err)
	}
}

func TestParseFingerprints(t *testing.T) {
	a, b := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("0", 64)
	got, err := ParseFingerprints(" " + strings.ToUpper(a[:7]) + a[7:] + ", " + b + " ")
	if err != nil || len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("ParseFingerprints = %v, %v", got, err)
	}
	if got, err := ParseFingerprints(""); err != nil || got != nil {
		t.Fatalf("empty: %v, %v", got, err)
	}
	for _, bad := range []string{"sha256:abc", "md5:" + strings.Repeat("a", 64), strings.Repeat("a", 64), a + ",,", "sha256:" + strings.Repeat("g", 64)} {
		if _, err := ParseFingerprints(bad); err == nil {
			t.Errorf("ParseFingerprints(%q) accepted", bad)
		}
	}
}

// The blob's size is asked before its content: a commit can put a file of any
// size at the key's path, and reading it whole to find out would hold all of
// it in kiln's memory (review nit). Over the cap, the content is never read.
func TestAnOversizedKeyFileIsNeverRead(t *testing.T) {
	ids, _ := newIdentity(t)
	repo := gittest.New(t)
	head := repo.Commit("huge", keyPath, strings.Repeat("x", 70<<10))
	f := execx.NewFake().On("git", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		return execx.NewSystem().Run(t.Context(), c)
	}})
	s := &Source{Runner: f, Path: keyPath, Identity: ids, Fingerprints: []string{testFP}}
	if _, err := s.Open(t.Context(), repo.Dir, head); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("err = %v, want ErrKeyMissing", err)
	}
	if f.Ran("git cat-file blob") {
		t.Fatalf("read the oversized blob:\n%s", f.Transcript())
	}
	if ids.reads != 0 {
		t.Fatal("read the identity for a file it will not open")
	}
}

// The repository key's public half is committed beside its encrypted key
// (ADR 0012), where `kiln signing init` writes it.
func TestPublicPathIsBesideTheKey(t *testing.T) {
	if got := PublicPath(DefaultPath); got != ".kiln/signing/cosign.pub" {
		t.Errorf("PublicPath = %q", got)
	}
}
