// Package remoteref asks the remote itself which commit a ref names.
//
// A box's clone is shared: an untrusted run's gate executes in a worktree of
// it and can write its .git, refs included (docs/isolation.md). A branch tip,
// a tag or a parked pull request head read from the clone is therefore only
// what the last writer left there, which may be a pull request's gate rather
// than a fetch (#220). Every trusted decision that rests on "this commit is
// the tip of that ref" asks the remote here instead: `git ls-remote`, at the
// moment of the decision.
//
// Nothing about the ask is read from the clone either. The URL is the
// operator's, from the box's own settings (boot.pinRemote), and git runs from the root directory with no
// system or global configuration and only the pinned URL's own protocol: a
// gate that writes .git/commondir, .git/config, an insteadOf or a credential
// helper while the ask is made cannot redirect it.
//
// The clone still holds the objects: a commit is named by its hash, so a
// forged object cannot pass for the remote's. Replace refs and grafts are off
// for every git kiln starts (execx.HardenGit).
package remoteref

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// DefaultTimeout bounds one ask, as gitcred bounds its probe: a watch tick
// asks while holding the repository lock.
const DefaultTimeout = 30 * time.Second

// neutralDir is where the ask runs: no repository can be found from it that
// the box user could have written, unlike the clone or the temporary
// directory.
const neutralDir = "/"

// Remote is the watched remote as kiln pinned it at boot.
type Remote struct {
	// Name is the remote's name in the clone, as the pipeline gives it. A
	// caller naming another remote is refused rather than redirected.
	Name string
	// URL is what is asked: the operator's, never read from the clone.
	URL string
	// From names the setting URL came from, for doctor and the logs.
	From string
	// Runner runs git; the box's token runner (boot's GitRunner), so a
	// private repository answers.
	Runner execx.Runner
	// Timeout bounds one ask. Zero is DefaultTimeout.
	Timeout time.Duration
	// Err is why no URL could be pinned; every ask fails with it.
	Err error
}

// Ref is a ref on the remote and the commit it resolves to: an annotated
// tag is peeled to its commit.
type Ref struct {
	Name string
	SHA  string
}

// List returns the remote's refs that match patterns, each peeled to the
// commit it names. A pattern ending in "*" matches every ref under that
// prefix; any other pattern matches that exact ref only. ls-remote matches a
// pattern against the tail of a ref name (refs/heads/main also matches
// refs/heads/x/refs/heads/main), so its answer is filtered here.
func (r Remote) List(ctx context.Context, name string, patterns ...string) ([]Ref, error) {
	if err := r.usable(name); err != nil {
		return nil, err
	}
	args := []string{
		"-c", "protocol.allow=never",
		"-c", "protocol." + scheme(r.URL) + ".allow=always",
		"ls-remote", "--", r.URL,
	}
	for _, p := range patterns {
		args = append(args, p)
		// An exact pattern does not match the peeled line of an annotated
		// tag, ref^{}; ask for it too, or the tag reads as its own object.
		if !strings.HasSuffix(p, "*") {
			args = append(args, p+"^{}")
		}
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := r.Runner.Run(ctx, execx.Cmd{
		Name: "git", Args: args, Dir: neutralDir, Env: askEnv(os.Environ(), scheme(r.URL)),
	})
	if err != nil {
		return nil, fmt.Errorf("remoteref: ask %s for %s: %w", r.Name, strings.Join(patterns, " "), err)
	}

	var order []string
	direct := map[string]string{}
	peeled := map[string]string{}
	for line := range strings.SplitSeq(res.Stdout, "\n") {
		sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok || !isObjectID(sha) {
			continue
		}
		if base, isPeeled := strings.CutSuffix(ref, "^{}"); isPeeled {
			peeled[base] = sha
			continue
		}
		if !matches(ref, patterns) {
			continue
		}
		if _, seen := direct[ref]; !seen {
			order = append(order, ref)
		}
		direct[ref] = sha
	}

	out := make([]Ref, 0, len(order))
	for _, ref := range order {
		sha := direct[ref]
		if p, ok := peeled[ref]; ok {
			sha = p
		}
		out = append(out, Ref{Name: ref, SHA: sha})
	}
	return out, nil
}

// Tip returns the commit the remote's ref names, and whether the remote has
// that ref at all. An error means the remote could not be asked: a caller
// deciding trust treats it as a refusal, never as the clone's answer.
func (r Remote) Tip(ctx context.Context, name, ref string) (string, bool, error) {
	if ref == "" || strings.Contains(ref, "*") {
		return "", false, fmt.Errorf("remoteref: %q is not one ref", ref)
	}
	refs, err := r.List(ctx, name, ref)
	if err != nil {
		return "", false, err
	}
	for _, got := range refs {
		if got.Name == ref {
			return got.SHA, true, nil
		}
	}
	return "", false, nil
}

func (r Remote) usable(name string) error {
	switch {
	case r.Err != nil:
		return fmt.Errorf("remoteref: no pinned URL for %s: %w", r.Name, r.Err)
	case r.URL == "" || r.Runner == nil:
		return errors.New("remoteref: no remote was pinned at boot")
	case strings.HasPrefix(r.URL, "-"):
		return fmt.Errorf("remoteref: %q is not a URL", r.URL)
	case name != "" && name != r.Name:
		return fmt.Errorf("remoteref: %q is not the pinned remote %q", name, r.Name)
	}
	return nil
}

// askEnv is env without any GIT_ variable a caller or the box's environment
// set (GIT_DIR, GIT_CONFIG_*, GIT_ASKPASS, ...), and with system and global
// configuration off and no prompt. The token runner adds its credential
// helper after this, as command-line configuration.
//
// Over ssh, ssh reads no configuration file either: a ProxyCommand or a
// LocalCommand in ~/.ssh/config is the box user's to write.
func askEnv(env []string, protocol string) []string {
	out := make([]string, 0, len(env)+3)
	for _, kv := range env {
		if strings.HasPrefix(kv, "GIT_") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0")
	if protocol == "ssh" {
		out = append(out, "GIT_SSH_COMMAND=ssh -F "+os.DevNull+" -o BatchMode=yes")
	}
	return out
}

// scheme is the protocol git uses for url, the only one an ask may use:
// https for the pinned GitHub URL, file for a local path, ssh for
// user@host:path.
func scheme(url string) string {
	if s, _, ok := strings.Cut(url, "://"); ok && s != "" && !strings.ContainsAny(s, "/@:") {
		return strings.ToLower(s)
	}
	if strings.HasPrefix(url, "/") || strings.HasPrefix(url, ".") {
		return "file"
	}
	if host, _, ok := strings.Cut(url, ":"); ok && !strings.Contains(host, "/") {
		return "ssh"
	}
	return "file"
}

func matches(name string, patterns []string) bool {
	for _, p := range patterns {
		if strings.Contains(strings.TrimSuffix(p, "*"), "*") {
			// refs/pull/*/head: "*" is one path segment.
			if ok, err := path.Match(p, name); err == nil && ok {
				return true
			}
			continue
		}
		if prefix, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, prefix) {
				return true
			}
			continue
		}
		if name == p {
			return true
		}
	}
	return false
}

// isObjectID accepts a SHA-1 or SHA-256 object id in hex.
func isObjectID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Fetch brings ref's objects from the pinned URL into the clone at repoDir,
// writing no ref (#269): a commit the remote named (Tip) that the clone
// does not hold yet. ref is one ref, or HEAD, the remote's default branch
// (#200).
//
// No git that talks to the remote reads the clone's configuration, which an
// untrusted run can write (review of #275): an insteadOf would redirect the
// fetch, an http.proxy with sslVerify off would see the token, a
// credential.helper would run. The fetch runs in a bare repository of
// kiln's own, outside the clone, with no system or global configuration and
// no templates; it borrows the clone's objects (alternates) so only what is
// missing travels. Each pack it received is indexed again from its bytes
// there (index-pack), and the pack and its index are then moved into the
// clone's object store as files: no git reads the clone's configuration on
// the way in either. Whoever uses the objects reads them hash-verified
// (gitobj, warden#456).
func (r Remote) Fetch(ctx context.Context, repoDir, name, ref string) error {
	if err := r.usable(name); err != nil {
		return err
	}
	if ref != "HEAD" && (!strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, "*:^~ \t")) {
		return fmt.Errorf("remoteref: %q is not one ref", ref)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	objects, err := cloneObjects(repoDir)
	if err != nil {
		return fmt.Errorf("remoteref: fetch %s from %s: %w", ref, r.Name, err)
	}
	scratch, err := os.MkdirTemp("", "kiln-fetch-")
	if err != nil {
		return fmt.Errorf("remoteref: %w", err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	bare := filepath.Join(scratch, "fetch.git")
	env := askEnv(os.Environ(), scheme(r.URL))
	// Only the fetch talks to the remote, on the Remote's runner (which may
	// hold its token); init and index-pack are local and run on kiln's own.
	git := func(runner execx.Runner, args ...string) error {
		_, err := runner.Run(ctx, execx.Cmd{Name: "git", Args: args, Dir: scratch, Env: env})
		return err
	}
	if err := git(local, "init", "-q", "--bare", "--template=", bare); err != nil {
		return fmt.Errorf("remoteref: fetch %s from %s: %w", ref, r.Name, err)
	}
	alternates := filepath.Join(bare, "objects", "info", "alternates")
	if err := os.MkdirAll(filepath.Dir(alternates), 0o700); err != nil {
		return fmt.Errorf("remoteref: %w", err)
	}
	if err := os.WriteFile(alternates, []byte(objects+"\n"), 0o600); err != nil {
		return fmt.Errorf("remoteref: %w", err)
	}
	if err := git(r.Runner,
		"--git-dir="+bare,
		"-c", "protocol.allow=never",
		"-c", "protocol."+scheme(r.URL)+".allow=always",
		// Keep what arrives as a pack, however small, to index it again.
		"-c", "fetch.unpackLimit=1",
		// Never ask the clone for its refs: git would spawn for-each-ref in
		// it, under its configuration, to advertise the borrowed objects.
		"-c", "core.alternateRefsCommand=true",
		// No housekeeping behind the fetch: git would start it detached,
		// outliving the trusted run's process sweep.
		"-c", "maintenance.auto=false",
		"-c", "gc.auto=0",
		"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
		r.URL, "+"+ref+":refs/kiln/fetched",
	); err != nil {
		return fmt.Errorf("remoteref: fetch %s from %s: %w", ref, r.Name, err)
	}
	packs, err := filepath.Glob(filepath.Join(bare, "objects", "pack", "*.pack"))
	if err != nil {
		return fmt.Errorf("remoteref: %w", err)
	}
	staging := filepath.Join(scratch, "verified")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return fmt.Errorf("remoteref: %w", err)
	}
	for i, pack := range packs {
		name := filepath.Join(staging, fmt.Sprintf("pack-kiln-fetched-%d-%d", os.Getpid(), i))
		if err := rename(pack, name+".pack"); err != nil {
			return fmt.Errorf("remoteref: %w", err)
		}
		// The index is computed from the pack's bytes, in kiln's repository.
		if err := git(local, "--git-dir="+bare, "index-pack", "-o", name+".idx", name+".pack"); err != nil {
			return fmt.Errorf("remoteref: index the fetched pack: %w", err)
		}
		dest := filepath.Join(objects, "pack", filepath.Base(name))
		// The pack first, its index last: git uses a pack once its index is there.
		if err := moveFile(name+".pack", dest+".pack"); err != nil {
			return fmt.Errorf("remoteref: %w", err)
		}
		if err := moveFile(name+".idx", dest+".idx"); err != nil {
			return fmt.Errorf("remoteref: %w", err)
		}
	}
	return nil
}

// cloneObjects is the object directory of the clone at repoDir, found from
// its files, not by asking git in it: .git, or the directory a .git file
// names, and that directory's commondir for a worktree.
func cloneObjects(repoDir string) (string, error) {
	gitDir := filepath.Join(repoDir, ".git")
	info, err := os.Stat(gitDir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		b, err := os.ReadFile(gitDir) //nolint:gosec // the clone's own .git file
		if err != nil {
			return "", err
		}
		target, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir: ")
		if !ok {
			return "", fmt.Errorf("%s is not a gitdir file", gitDir)
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(repoDir, target)
		}
		gitDir = target
		if b, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil { //nolint:gosec // the clone's own
			common := strings.TrimSpace(string(b))
			if !filepath.IsAbs(common) {
				common = filepath.Join(gitDir, common)
			}
			gitDir = common
		}
	}
	objects := filepath.Join(gitDir, "objects")
	if info, err := os.Stat(objects); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s has no object directory", repoDir)
	}
	return filepath.Clean(objects), nil
}

// moveFile renames from to to, copying across file systems (the scratch
// directory may be on another volume than the clone).
func moveFile(from, to string) error {
	if err := rename(from, to); err == nil {
		return nil
	}
	return copyInto(from, to)
}

// local runs the fetch's local-only steps; a test makes one fail.
var local execx.Runner = execx.NewSystem()

// rename is os.Rename; a test stands in a cross-device failure.
var rename = os.Rename

// copyInto copies from to to through a temporary file it creates itself,
// exclusively (os.CreateTemp: O_EXCL, a random name) beside to, synced and
// made read-only before it is renamed over to: a link planted at a
// predictable name is never written through (review of #275, as #267).
func copyInto(from, to string) error {
	src, err := os.Open(from) //nolint:gosec // kiln's own scratch file
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(to), filepath.Base(to)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if _, err := io.Copy(tmp, src); err != nil {
		return err
	}
	if err := tmp.Chmod(0o444); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, to); err != nil {
		_ = os.Remove(name)
		done = true
		return err
	}
	done = true
	return nil
}
