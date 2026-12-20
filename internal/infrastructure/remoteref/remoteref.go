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
	"os"
	"path"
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
// does not hold yet. The clone's own remote, which an untrusted run can
// point anywhere, is never asked. What arrives is only objects, read
// hash-verified by whoever uses them (gitobj, warden#456).
func (r Remote) Fetch(ctx context.Context, repoDir, name, ref string) error {
	if err := r.usable(name); err != nil {
		return err
	}
	if !strings.HasPrefix(ref, "refs/") || strings.ContainsAny(ref, "*:^~ \t") {
		return fmt.Errorf("remoteref: %q is not one ref", ref)
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := r.Runner.Run(ctx, execx.Cmd{
		Name: "git",
		Args: []string{
			"-c", "protocol.allow=never",
			"-c", "protocol." + scheme(r.URL) + ".allow=always",
			"fetch", "--quiet", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules",
			r.URL, ref,
		},
		Dir: repoDir, Env: askEnv(os.Environ(), scheme(r.URL)),
	})
	if err != nil {
		return fmt.Errorf("remoteref: fetch %s from %s: %w", ref, r.Name, err)
	}
	return nil
}
