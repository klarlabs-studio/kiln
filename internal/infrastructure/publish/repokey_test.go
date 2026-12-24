package publish

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/config"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/cosignkey"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/signingkey"
	"go.klarlabs.de/kiln/internal/infrastructure/sopsage"
)

// repoKeyPEM is a real cosign private key, made when the tests start and
// never committed (#156), and repoKeyFP its public key's fingerprint, which
// the box pins. repoKeyBody is its first base64 line, random and so
// distinctive: any file, environment or argv it appears in outside cosign's
// fd 3 is a leak.
var repoKeyPEM, repoKeyFP, repoKeyBody = fixtureKey()

func fixtureKey() (string, string, string) {
	priv, pub, err := cosignkey.Generate()
	if err != nil {
		panic(err)
	}
	fp, err := cosignkey.Fingerprint(pub)
	if err != nil {
		panic(err)
	}
	return string(priv), fp, strings.Split(string(priv), "\n")[1]
}

// heldIdentity is the box's identity in memory, standing in for the keychain.
type heldIdentity struct {
	id      *age.HybridIdentity
	err     error
	onRead  func()
	present error
}

func (h *heldIdentity) Identity(context.Context) ([]age.Identity, error) {
	if h.onRead != nil {
		h.onRead()
	}
	if h.err != nil {
		return nil, h.err
	}
	return []age.Identity{h.id}, nil
}

func (h *heldIdentity) Present(context.Context) error { return h.present }

// encryptTo is plain as a SOPS document for one recipient.
func encryptTo(t *testing.T, plain, recipient string) []byte {
	t.Helper()
	doc, err := sopsage.Encrypt([]byte(plain), []string{recipient}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// keyedRepo commits an image source and the encrypted repository key.
func keyedRepo(t *testing.T) (*gittest.Repo, string, *heldIdentity) {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := sopsage.Encrypt([]byte(repoKeyPEM), []string{id.Recipient().String()}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	repo := gittest.New(t)
	repo.Commit("image", "Dockerfile", "FROM scratch\n")
	head := repo.Commit("key", signingkey.DefaultPath, string(doc))
	return repo, head, &heldIdentity{id: id}
}

func keySource(runner execx.Runner, ids signingkey.IdentitySource) *signingkey.Source {
	return &signingkey.Source{Runner: runner, Path: signingkey.DefaultPath, Identity: ids, Fingerprints: []string{repoKeyFP}}
}

// signingCalls are the cosign invocations that sign with kiln's key; `attach`
// uploads warden's envelope as it is and signs nothing.
func signing(c execx.Cmd) bool {
	return len(c.Args) > 0 && (c.Args[0] == "sign" || c.Args[0] == "attest")
}

func TestRepositoryKeyReachesOnlyCosignAndOnlyOnFd3(t *testing.T) {
	repo, head, ids := keyedRepo(t)
	fake := dockerFake(t)
	got := map[string]string{}
	fake.On("cosign", execx.Response{Fn: func(c execx.Cmd) (execx.Result, error) {
		if len(c.ExtraFiles) == 1 {
			b, _ := io.ReadAll(c.ExtraFiles[0])
			got[c.Args[0]] = string(b)
		}
		return execx.Result{}, nil
	}})

	d := newPublisher(fake)
	d.Keys = keySource(fake, ids)
	art := cfg(config.TagSHA, config.TagLatest)
	art.SBOM = false
	if _, err := d.Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: art,
	}); err != nil {
		t.Fatalf("Publish: %v\n%s", err, fake.Transcript())
	}

	for _, op := range []string{"sign", "attest"} {
		if got[op] != repoKeyPEM {
			t.Errorf("cosign %s did not read the key from fd 3", op)
		}
	}
	for _, c := range fake.Calls() {
		line := c.String()
		for _, kv := range c.Env {
			if strings.Contains(kv, repoKeyBody) || strings.HasPrefix(kv, "AGE-SECRET-KEY") {
				t.Errorf("%s: the key is in the environment", line)
			}
		}
		if strings.Contains(line, repoKeyBody) {
			t.Errorf("%s: the key is in argv", line)
		}
		switch {
		case c.Name == "cosign" && signing(c):
			if !slices.Contains(c.Args, signingkey.CosignKeyArg) || len(c.ExtraFiles) != 1 {
				t.Errorf("%s: signs without the pipe", line)
			}
			if !slices.Contains(c.Env, "COSIGN_PASSWORD=") {
				t.Errorf("%s: COSIGN_PASSWORD is not set empty, so cosign may prompt or use another key's password", line)
			}
		default:
			if len(c.ExtraFiles) != 0 {
				t.Errorf("%s: was handed a file", line)
			}
		}
	}
}

// The key is decrypted twice: once before the build, to find out whether the
// box can sign at all, and zeroed straight away (review S-3); and again after
// the push, held for the signing calls only. Never through the build.
func TestRepositoryKeyIsCheckedBeforeTheBuildAndHeldOnlyAfterThePush(t *testing.T) {
	repo, head, ids := keyedRepo(t)
	fake := dockerFake(t)
	var reads []bool // for each identity read: had docker built or pushed yet?
	pushedBeforeRead := false
	defer func() {
		if len(reads) != 2 || reads[0] || !reads[1] {
			t.Errorf("identity reads (pushed yet?) = %v, want [false true]", reads)
		}
	}()
	ids.onRead = func() {
		reads = append(reads, fake.Ran("docker buildx build") || fake.Ran("docker push"))
		pushedBeforeRead = fake.Ran("docker push")
	}

	d := newPublisher(fake)
	d.Keys = keySource(fake, ids)
	if _, err := d.Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: cfg(config.TagSHA, config.TagLatest),
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if !pushedBeforeRead {
		t.Fatal("the identity was read before the build finished: the key was held through the build")
	}
}

// capturing records the key a publish opened, so the test can check that
// the publish closed it.
type capturing struct {
	*signingkey.Source
	key *signingkey.Key
}

func (c *capturing) Open(ctx context.Context, dir, sha string) (*signingkey.Key, error) {
	k, err := c.Source.Open(ctx, dir, sha)
	c.key = k
	return k, err
}

func TestRepositoryKeyIsClosedAfterThePublish(t *testing.T) {
	for _, fail := range []bool{false, true} {
		repo, head, ids := keyedRepo(t)
		fake := dockerFake(t)
		if fail {
			fake.On("cosign attest", execx.Response{ExitCode: 1, Stderr: "UNAUTHORIZED"})
		}
		src := &capturing{Source: keySource(fake, ids)}
		d := newPublisher(fake)
		d.Keys = src
		_, err := d.Publish(t.Context(), ports.PublishRequest{
			RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: cfg(config.TagSHA, config.TagLatest),
		})
		if fail != (err != nil) {
			t.Fatalf("fail=%v: err = %v", fail, err)
		}
		if src.key == nil {
			t.Fatalf("fail=%v: no key was opened", fail)
		}
		if _, err := src.key.Pipe(); err == nil {
			t.Fatalf("fail=%v: the key is still open after the publish", fail)
		}
	}
}

func TestRepositoryKeyFailuresFailClosed(t *testing.T) {
	t.Run("identity missing at signing time", func(t *testing.T) {
		repo, head, ids := keyedRepo(t)
		ids.err = signingkey.ErrIdentityMissing
		fake := dockerFake(t)
		d := newPublisher(fake)
		d.Keys = keySource(fake, ids)
		_, err := d.Publish(t.Context(), ports.PublishRequest{
			RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: cfg(config.TagSHA, config.TagLatest),
		})
		if !errors.Is(err, signingkey.ErrIdentityMissing) {
			t.Fatalf("err = %v", err)
		}
		if fake.Ran("cosign") {
			t.Fatalf("cosign ran without the repository key:\n%s", fake.Transcript())
		}
	})
	t.Run("checked before the build", func(t *testing.T) {
		for name, mk := range map[string]func(*heldIdentity){
			// As the keychain answers for a missing item: neither present nor
			// readable.
			"no identity": func(h *heldIdentity) { h.present, h.err = signingkey.ErrIdentityMissing, signingkey.ErrIdentityMissing },
		} {
			t.Run(name, func(t *testing.T) {
				repo, head, ids := keyedRepo(t)
				mk(ids)
				fake := dockerFake(t)
				d := newPublisher(fake)
				d.Keys = keySource(fake, ids)
				if _, err := d.Publish(t.Context(), ports.PublishRequest{
					RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: cfg(config.TagSHA, config.TagLatest),
				}); err == nil {
					t.Fatal("published without a usable key")
				}
				if fake.Ran("docker") || fake.Ran("cosign") {
					t.Fatalf("built or signed although the key could not be used:\n%s", fake.Transcript())
				}
			})
		}
		// Review S-3: what only decrypting finds used to surface after
		// `docker push`, leaving an unsigned image and a moved tag behind.
		_, _, box := keyedRepo(t)
		recipient := box.id.Recipient().String()
		otherBox, err := age.GenerateHybridIdentity()
		if err != nil {
			t.Fatal(err)
		}
		otherKey, _, _ := fixtureKey()
		for name, doc := range map[string]func(t *testing.T) []byte{
			"encrypted for another box": func(t *testing.T) []byte {
				return encryptTo(t, repoKeyPEM, otherBox.Recipient().String())
			},
			"not a private key": func(t *testing.T) []byte { return encryptTo(t, "hunter2\n", recipient) },
			"a key the box does not pin": func(t *testing.T) []byte {
				return encryptTo(t, otherKey, recipient)
			},
			"a MAC that does not authenticate": func(t *testing.T) []byte {
				var m map[string]any
				if err := json.Unmarshal(encryptTo(t, repoKeyPEM, recipient), &m); err != nil {
					t.Fatal(err)
				}
				m["sops"].(map[string]any)["lastmodified"] = "2001-01-01T00:00:00Z"
				b, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				return b
			},
		} {
			t.Run(name, func(t *testing.T) {
				repo := gittest.New(t)
				repo.Commit("image", "Dockerfile", "FROM scratch\n")
				head := repo.Commit("key", signingkey.DefaultPath, string(doc(t)))
				fake := dockerFake(t)
				d := newPublisher(fake)
				d.Keys = keySource(fake, box)
				if _, err := d.Publish(t.Context(), ports.PublishRequest{
					RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: cfg(config.TagSHA, config.TagLatest),
				}); err == nil {
					t.Fatal("published with a key it cannot sign with")
				}
				if fake.Ran("docker") || fake.Ran("cosign") {
					t.Fatalf("built or pushed before finding the key unusable:\n%s", fake.Transcript())
				}
			})
		}

		repo := gittest.New(t)
		head := repo.Commit("image", "Dockerfile", "FROM scratch\n")
		fake := dockerFake(t)
		d := newPublisher(fake)
		_, _, ids := keyedRepo(t)
		d.Keys = keySource(fake, ids)
		if _, err := d.Publish(t.Context(), ports.PublishRequest{
			RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: cfg(config.TagSHA, config.TagLatest),
		}); !errors.Is(err, signingkey.ErrKeyMissing) {
			t.Fatalf("a commit without the key: err = %v", err)
		}
		if fake.Ran("docker") {
			t.Fatal("built a commit that has no signing key")
		}
	})
}

// The probe: real processes. docker and cosign are scripts that write what
// they can see (their environment, fd 3, the temp directory) to a log, so the
// test checks what a child actually received rather than what kiln meant to
// give it. docker stands for every non-signing child, the build included.
const probeScript = `#!/bin/sh
tool=$(basename "$0")
log="$PROBE_DIR/$tool.$$"
{
  echo "argv: $*"
  echo "--- env"; env
  echo "--- fd3"; cat /dev/fd/3 2>/dev/null
  echo "--- tmp"; find "${TMPDIR:-/tmp}" -type f 2>/dev/null | while read -r f; do cat "$f" 2>/dev/null; done
} > "$log"
if [ "$tool" = docker ] && [ "$1" = image ]; then
  printf '["%s"]\n' "$PROBE_IMAGE@$PROBE_DIGEST"
fi
exit 0
`

func TestProbeBuildStepsCannotReadTheIdentityOrTheKey(t *testing.T) {
	repo, head, ids := keyedRepo(t)
	bin, probes, tmp := t.TempDir(), t.TempDir(), t.TempDir()
	for _, tool := range []string{"docker", "cosign"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(probeScript), 0o700); err != nil { //nolint:gosec // test stub
			t.Fatal(err)
		}
	}
	t.Setenv("PROBE_DIR", probes)
	t.Setenv("PROBE_IMAGE", image)
	t.Setenv("PROBE_DIGEST", digest)
	t.Setenv("TMPDIR", tmp)
	// What a box carries today must not reach the signing children either.
	t.Setenv("KILN_SIGNING_IDENTITY", "keychain:probe")

	runner := execx.NewSystem()
	d := newPublisher(runner)
	d.Docker, d.Cosign = filepath.Join(bin, "docker"), filepath.Join(bin, "cosign")
	d.Keys = keySource(runner, ids)
	if _, err := d.Publish(t.Context(), ports.PublishRequest{
		RepoDir: repo.Dir, SHA: head, Ref: "refs/heads/main", Artifact: cfg(config.TagSHA, config.TagLatest),
	}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	identity := ids.id.String()
	logs, err := os.ReadDir(probes)
	if err != nil || len(logs) == 0 {
		t.Fatalf("no probe ran: %v", err)
	}
	signedFromPipe := 0
	for _, e := range logs {
		b, err := os.ReadFile(filepath.Join(probes, e.Name())) //nolint:gosec // test probe
		if err != nil {
			t.Fatal(err)
		}
		log := string(b)
		if strings.Contains(log, identity) {
			t.Errorf("%s saw the age identity", e.Name())
		}
		env, rest, _ := strings.Cut(log, "--- fd3")
		fd3, tmpFiles, _ := strings.Cut(rest, "--- tmp")
		if strings.Contains(env, repoKeyBody) {
			t.Errorf("%s had the key in its environment or argv", e.Name())
		}
		if strings.Contains(tmpFiles, repoKeyBody) {
			t.Errorf("%s found the key in a temp file", e.Name())
		}
		argv := strings.SplitN(log, "\n", 2)[0]
		isSigning := strings.HasPrefix(e.Name(), "cosign.") &&
			(strings.HasPrefix(argv, "argv: sign ") || strings.HasPrefix(argv, "argv: attest "))
		switch {
		case isSigning && strings.Contains(fd3, repoKeyBody):
			signedFromPipe++
		case strings.Contains(fd3, repoKeyBody):
			t.Errorf("%s (%s) could read the key on fd 3", e.Name(), argv)
		}
	}
	if signedFromPipe < 2 {
		t.Errorf("cosign sign and attest read the key from fd 3 %d times, want 2", signedFromPipe)
	}

	// Nothing kiln left behind holds the key: not the temp directory, not the
	// repository (the encrypted file is in .git, and has no plaintext).
	for _, root := range []string{tmp, repo.Dir} {
		_ = filepath.WalkDir(root, func(p string, de fs.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return nil //nolint:nilerr // a vanished temp file is not a finding
			}
			b, _ := os.ReadFile(p) //nolint:gosec // test probe
			if strings.Contains(string(b), repoKeyBody) || strings.Contains(string(b), identity) {
				t.Errorf("%s holds key material after the publish", p)
			}
			return nil
		})
	}
}

func TestBinaryReleasesAreNeverHandedARepositoryKey(t *testing.T) {
	g := NewGoreleaser(execx.NewFake(), nil, "token", false)
	g.RepositoryKey = true
	_, err := g.Publish(t.Context(), ports.PublishRequest{
		RepoDir: t.TempDir(), SHA: "abc", Ref: "refs/tags/v1.0.0",
		Artifact: config.Artifact{Kind: config.KindBinaries},
	})
	if !errors.Is(err, ErrRepositoryKeyForBinaries) {
		t.Fatalf("err = %v, want ErrRepositoryKeyForBinaries", err)
	}
}
