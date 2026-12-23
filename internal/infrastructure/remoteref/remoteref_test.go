package remoteref

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// rewritten is a box clone whose local refs an untrusted run has rewritten:
// origin/main, the local main and a tag now name a commit the remote never
// had on them (#220). Only the remote's own answer is the truth.
func rewritten(t *testing.T) (upstream, box *gittest.Repo, tip, planted string) {
	t.Helper()
	upstream = gittest.New(t)
	tip = upstream.Commit("first", "app.txt", "one\n")
	upstream.Tag("v1.0.0")
	box = upstream.Clone(t)
	box.Git("fetch", "-q", "origin", "+refs/tags/*:refs/tags/*")
	planted = box.Commit("planted by a pull request's gate", "app.txt", "two\n")
	box.Git("update-ref", "refs/remotes/origin/main", planted)
	box.Git("update-ref", "refs/heads/main", planted)
	box.Git("tag", "-f", "v1.0.0", planted)
	box.Git("tag", "v9.9.9", planted)
	return upstream, box, tip, planted
}

// pinned is the remote as boot pins it: upstream's URL, never re-read.
func pinned(upstream *gittest.Repo) Remote {
	return Remote{Name: "origin", URL: upstream.Dir, Runner: execx.NewSystem()}
}

func TestTipAsksTheRemoteNotTheClone(t *testing.T) {
	upstream, _, tip, planted := rewritten(t)
	got, ok, err := pinned(upstream).Tip(t.Context(), "origin", "refs/heads/main")
	if err != nil || !ok {
		t.Fatalf("Tip: %q, %v, %v", got, ok, err)
	}
	if got == planted || got != tip {
		t.Fatalf("Tip = %s, want the remote's %s (the clone says %s)", got, tip, planted)
	}
}

func TestTagsArePeeledAndOnlyTheRemotes(t *testing.T) {
	upstream, _, tip, _ := rewritten(t)
	got, err := pinned(upstream).List(t.Context(), "origin", "refs/tags/*")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "refs/tags/v1.0.0" || got[0].SHA != tip {
		t.Fatalf("tags = %+v, want only v1.0.0 at %s: the clone's planted and moved tags are not the remote's", got, tip)
	}
}

// ls-remote matches a pattern against the tail of a ref: refs/heads/main also
// matches refs/heads/evil/refs/heads/main. Tip answers for the exact ref only.
func TestTipMatchesTheExactRefOnly(t *testing.T) {
	upstream, _, tip, _ := rewritten(t)
	decoy := upstream.Commit("decoy", "decoy.txt", "x\n")
	upstream.Git("update-ref", "refs/heads/evil/refs/heads/main", decoy)
	upstream.Git("reset", "-q", "--hard", tip)
	upstream.Git("update-ref", "refs/heads/main", tip)

	got, ok, err := pinned(upstream).Tip(t.Context(), "origin", "refs/heads/main")
	if err != nil || !ok || got != tip {
		t.Fatalf("Tip = %q, %v, %v; want %s", got, ok, err, tip)
	}
	if _, ok, err := pinned(upstream).Tip(t.Context(), "origin", "refs/heads/nope"); ok || err != nil {
		t.Fatalf("a branch the remote lacks: ok = %v, err = %v", ok, err)
	}
}

func TestAnUnreachableRemoteIsAnErrorNotAnAnswer(t *testing.T) {
	upstream, _, _, _ := rewritten(t)
	gone := pinned(upstream)
	gone.URL = upstream.Dir + "/does-not-exist"
	if _, ok, err := gone.Tip(t.Context(), "origin", "refs/heads/main"); err == nil || ok {
		t.Fatalf("ok = %v, err = %v; want an error", ok, err)
	}
}

func TestOnlyThePinnedRemoteIsAsked(t *testing.T) {
	upstream, _, _, _ := rewritten(t)
	if _, _, err := pinned(upstream).Tip(t.Context(), "fork", "refs/heads/main"); err == nil {
		t.Error("a remote other than the pinned one was asked")
	}
	if _, _, err := (Remote{Name: "origin"}).Tip(t.Context(), "origin", "refs/heads/main"); err == nil {
		t.Error("a remote with no pinned URL answered")
	}
}

// #220 review B1: the URL used to come from the clone's configuration, and a
// gate can write .git/commondir, which points git at a .git of its own,
// config and objects included. The git guard did not watch it. The ask now
// uses the URL pinned at boot and runs outside the clone.
func TestACommondirPlantedInTheCloneDoesNotRedirectTheAsk(t *testing.T) {
	upstream, box, tip, _ := rewritten(t)
	evil := gittest.New(t)
	evilTip := evil.Commit("the attacker's", "app.txt", "evil\n")

	// The gate's own .git: a copy of the box's, whose origin is the attacker's.
	evilGit := filepath.Join(t.TempDir(), "evil.git")
	run(t, "cp", "-R", filepath.Join(box.Dir, ".git"), evilGit)
	run(t, "git", "--git-dir="+evilGit, "config", "remote.origin.url", evil.Dir)
	if err := os.WriteFile(filepath.Join(box.Dir, ".git", "commondir"), []byte(evilGit+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The plant works: asked through the clone, origin is the attacker's.
	if out := box.Git("ls-remote", "origin", "refs/heads/main"); !strings.HasPrefix(out, evilTip) {
		t.Fatalf("setup: the clone's origin answers %q, want the attacker's %s", out, evilTip)
	}

	got, ok, err := pinned(upstream).Tip(t.Context(), "origin", "refs/heads/main")
	if err != nil || !ok || got != tip {
		t.Fatalf("Tip = %q, %v, %v; want the pinned remote's %s, not the attacker's %s", got, ok, err, tip, evilTip)
	}
}

// Global configuration (an insteadOf, a credential helper) and GIT_ variables
// of kiln's own environment do not reach the ask.
func TestAnAskReadsNoGlobalConfiguration(t *testing.T) {
	upstream, _, tip, _ := rewritten(t)
	evil := gittest.New(t)
	evil.Commit("the attacker's", "app.txt", "evil\n")
	global := filepath.Join(t.TempDir(), "gitconfig")
	cfg := "[url \"" + evil.Dir + "\"]\n\tinsteadOf = " + upstream.Dir + "\n"
	if err := os.WriteFile(global, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	t.Setenv("HOME", filepath.Dir(global))
	t.Setenv("GIT_DIR", filepath.Join(evil.Dir, ".git"))

	got, ok, err := pinned(upstream).Tip(t.Context(), "origin", "refs/heads/main")
	if err != nil || !ok || got != tip {
		t.Fatalf("Tip = %q, %v, %v; want %s", got, ok, err, tip)
	}
}

// Only the pinned URL's own protocol runs: a URL that would start a command
// (ext::) is refused, whatever turned the remote into it.
func TestOnlyThePinnedProtocolRuns(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	r := Remote{Name: "origin", URL: "ext::sh -c touch% " + marker, Runner: execx.NewSystem()}
	if _, _, err := r.Tip(t.Context(), "origin", "refs/heads/main"); err == nil {
		t.Error("an ext:: remote answered")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the ext:: remote's command ran")
	}
	for url, want := range map[string]string{
		"https://github.com/o/r.git": "https", "/srv/r.git": "file", "file:///srv/r.git": "file",
		"git@github.com:o/r.git": "ssh", "ssh://git@host/r.git": "ssh", "ext::sh -c x": "ssh",
	} {
		if got := scheme(url); got != want {
			t.Errorf("scheme(%q) = %q, want %q", url, got, want)
		}
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil { //nolint:gosec // test fixture
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

// An annotated tag asked for by name peels to its commit, not to the tag
// object: the clone's checkout and warden's note are bound to the commit.
func TestTipPeelsAnAnnotatedTag(t *testing.T) {
	upstream, _, tip, _ := rewritten(t)
	got, ok, err := pinned(upstream).Tip(t.Context(), "origin", "refs/tags/v1.0.0")
	if err != nil || !ok || got != tip {
		t.Fatalf("Tip(v1.0.0) = %q, %v, %v; want the commit %s", got, ok, err, tip)
	}
}

// Fetch brings a ref's objects from the pinned URL into the clone (#269),
// writing no ref: the clone's own remote, which an untrusted run can point
// anywhere, is never what is asked.
func TestFetchBringsTheObjectsFromThePinnedURL(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	box := upstream.Clone(t)
	later := upstream.Commit("later", "app.txt", "two\n")
	box.Git("remote", "set-url", "origin", t.TempDir())
	refsBefore := box.Git("for-each-ref")

	r := Remote{Name: "origin", URL: upstream.Dir, Runner: execx.NewSystem()}
	if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if typ := box.Git("cat-file", "-t", later); typ != "commit" {
		t.Errorf("the remote's tip is not in the clone: %q", typ)
	}
	if after := box.Git("for-each-ref"); after != refsBefore {
		t.Errorf("Fetch wrote refs:\n%s\nwant\n%s", after, refsBefore)
	}
	for _, bad := range []struct{ name, ref string }{{"other", "refs/heads/main"}, {"origin", ""}, {"origin", "refs/heads/*"}, {"origin", "--upload-pack=x"}} {
		if err := r.Fetch(t.Context(), box.Dir, bad.name, bad.ref); err == nil {
			t.Errorf("Fetch(%q, %q): no error", bad.name, bad.ref)
		}
	}
}

// The default branch's tip, as the remote's HEAD names it, can be fetched
// too (#200): warden reads its status setting there (ADR 0015 §2.6), and a
// box need not know the branch's name. Only HEAD itself: no expression of
// it, and still no refspec.
func TestFetchBringsTheDefaultBranchsTip(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	box := upstream.Clone(t)
	later := upstream.Commit("later", "app.txt", "two\n")
	refsBefore := box.Git("for-each-ref")

	r := Remote{Name: "origin", URL: upstream.Dir, Runner: execx.NewSystem()}
	if err := r.Fetch(t.Context(), box.Dir, "origin", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if typ := box.Git("cat-file", "-t", later); typ != "commit" {
		t.Errorf("the default branch's tip is not in the clone: %q", typ)
	}
	if after := box.Git("for-each-ref"); after != refsBefore {
		t.Errorf("Fetch wrote refs:\n%s\nwant\n%s", after, refsBefore)
	}
	for _, bad := range []string{"HEAD^", "HEAD:refs/heads/x", "HEAD~1", "FETCH_HEAD", "head"} {
		if err := r.Fetch(t.Context(), box.Dir, "origin", bad); err == nil {
			t.Errorf("Fetch(%q): no error", bad)
		}
	}
}

// The clone's own configuration steers nothing (review of #275): an
// insteadOf that rewrites the pinned URL to another repository, an HTTP
// proxy with TLS checks off, a credential helper that runs a command.
// Fetch asks the pinned URL from a repository of kiln's own, so what
// arrives is the pinned remote's tip, and nothing in the clone's config ran.
func TestFetchIgnoresTheClonesConfiguration(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	box := upstream.Clone(t)
	later := upstream.Commit("later", "app.txt", "two\n")
	evil := gittest.New(t)
	evilTip := evil.Commit("evil", "app.txt", "evil\n")
	ran := filepath.Join(t.TempDir(), "helper-ran")
	box.Git("config", "url."+evil.Dir+".insteadOf", upstream.Dir)
	box.Git("config", "http.proxy", "http://127.0.0.1:9")
	box.Git("config", "http.sslVerify", "false")
	box.Git("config", "credential.helper", "!touch "+ran)
	// And the box user's global configuration, which a run can write too.
	global := filepath.Join(t.TempDir(), "gitconfig")
	other := gittest.New(t)
	otherTip := other.Commit("other", "app.txt", "other\n")
	if err := os.WriteFile(global, []byte("[url \""+other.Dir+"\"]\n\tinsteadOf = "+upstream.Dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)

	r := Remote{Name: "origin", URL: upstream.Dir, Runner: execx.NewSystem()}
	if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if typ := box.Git("cat-file", "-t", later); typ != "commit" {
		t.Errorf("the pinned remote's tip is not in the clone: %q", typ)
	}
	if out, err := exec.Command("git", "-C", box.Dir, "cat-file", "-e", evilTip).CombinedOutput(); err == nil {
		t.Errorf("the clone's insteadOf redirected the fetch: %s is in the clone (%s)", evilTip[:7], out)
	}
	if err := exec.Command("git", "-C", box.Dir, "cat-file", "-e", otherTip).Run(); err == nil {
		t.Errorf("the global insteadOf redirected the fetch: %s is in the clone", otherTip[:7])
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the clone's credential helper ran")
	}
	// What arrived is indexed from its bytes: git reads it whole.
	if out, err := exec.Command("git", "-C", box.Dir, "fsck", "--no-dangling", "--connectivity-only").CombinedOutput(); err != nil {
		t.Errorf("fsck after the fetch: %v\n%s", err, out)
	}
}

// tracing runs git with GIT_TRACE into a file, so a test sees every git
// process it spawns.
type tracing struct {
	execx.Runner
	file string
}

func (t tracing) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if c.Env != nil {
		c.Env = append(append([]string(nil), c.Env...), "GIT_TRACE="+t.file)
	}
	return t.Runner.Run(ctx, c)
}

// The clone is never asked for its refs either (review of #275): the
// fetch borrows its objects through alternates, and git would otherwise
// spawn `for-each-ref` in it to advertise them, under the clone's config.
func TestFetchSpawnsNoGitUnderTheClone(t *testing.T) {
	upstream := gittest.New(t)
	upstream.Commit("first", "app.txt", "one\n")
	box := upstream.Clone(t)
	later := upstream.Commit("later", "app.txt", "two\n")
	trace := filepath.Join(t.TempDir(), "trace")

	r := Remote{Name: "origin", URL: upstream.Dir, Runner: tracing{execx.NewSystem(), trace}}
	if err := r.Fetch(t.Context(), box.Dir, "origin", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	if typ := box.Git("cat-file", "-t", later); typ != "commit" {
		t.Fatalf("the remote's tip is not in the clone: %q", typ)
	}
	raw, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("no trace: %v", err)
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if strings.Contains(line, "run_command") && strings.Contains(line, "for-each-ref") {
			t.Errorf("git asked the clone for its refs: %s", line)
		}
	}
}

// The copy that stands in for a rename across file systems writes through
// a temporary file it created itself, exclusively (review of #275, as #267
// did for the git guard): a link planted at a predictable name beside the
// destination is never written through.
func TestCopyIntoNeverWritesThroughAPlantedLink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	to := filepath.Join(dir, "pack-x.pack")
	if err := os.Symlink(victim, to+".tmp"); err != nil {
		t.Fatal(err)
	}
	from := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(from, []byte("pack bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := copyInto(from, to); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "untouched" {
		t.Errorf("the planted link was written through: victim holds %q", b)
	}
	if b, _ := os.ReadFile(to); string(b) != "pack bytes" {
		t.Errorf("destination holds %q", b)
	}
	if info, err := os.Stat(to); err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Errorf("destination mode: %v, %v; want read-only", info, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("a temporary file was left behind: %s", e.Name())
		}
	}
}
