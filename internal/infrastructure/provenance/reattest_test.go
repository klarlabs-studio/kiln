package provenance

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/gittest"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// wardenNeedingDefaultBranch stands in for warden 0.56.1's verify: a note
// that carries "signature" is signed; a re-attested one (reattested_from)
// verifies only where origin has a default branch ref, as warden refuses it
// otherwise ("origin has no default branch ref"). It records the commit
// origin's default branch named when it was asked.
type wardenNeedingDefaultBranch struct {
	system execx.Runner
	base   []string
	// before runs as warden is asked.
	before func()
	// seen gets the repository warden is asked in.
	seen func(dir string)
}

func (w *wardenNeedingDefaultBranch) LookPath(name string) (string, error) { return name, nil }

func (w *wardenNeedingDefaultBranch) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if c.Name != "warden" {
		return w.system.Run(ctx, c)
	}
	if w.before != nil {
		w.before()
	}
	if w.seen != nil {
		w.seen(c.Dir)
	}
	commit := ""
	for i, a := range c.Args {
		if a == "--commit" && i+1 < len(c.Args) {
			commit = c.Args[i+1]
		}
	}
	shown, err := w.system.Run(ctx, execx.Cmd{Name: "git", Args: []string{"notes", "--ref=warden", "show", commit}, Dir: c.Dir})
	if err != nil || !strings.Contains(shown.Output(), `"signature"`) {
		return execx.Result{}, &execx.ExitError{Code: 1}
	}
	if !strings.Contains(shown.Output(), `"reattested_from"`) {
		return execx.Result{}, nil
	}
	base, err := w.system.Run(ctx, execx.Cmd{Name: "git", Args: []string{"rev-parse", "--verify", "-q", "refs/remotes/origin/HEAD^{commit}"}, Dir: c.Dir})
	if err != nil {
		return execx.Result{Stderr: "origin has no default branch ref"}, &execx.ExitError{Code: 1}
	}
	w.base = append(w.base, base.Output())
	return execx.Result{}, nil
}

// heldSource is the commit the fixtures' notes re-attest from, which the
// box holds as a commit of its own, reachable from no branch, as a squash
// merge's source is: its bytes are fixed (heldSourceCommit), so its id is.
const heldSource = "fe44649c145a400fca2306fc0279921ce569e3ba"

// heldSourceCommit is heldSource's bytes: the empty tree, no parent.
const heldSourceCommit = "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\n" +
	"author kiln <> 0 +0000\ncommitter kiln <> 0 +0000\n\nthe source a note re-attests\n"

// holdSource writes heldSource into the box's clone at dir.
func holdSource(t *testing.T, b *gittest.Repo) {
	t.Helper()
	commit := filepath.Join(t.TempDir(), "commit")
	if err := os.WriteFile(commit, []byte(heldSourceCommit), 0o600); err != nil {
		t.Fatal(err)
	}
	b.Git("hash-object", "-t", "tree", "-w", "/dev/null")
	if id := b.Git("hash-object", "-t", "commit", "-w", commit); id != heldSource {
		t.Fatalf("setup: the source commit is %s, want %s", id, heldSource)
	}
}

// reattestFixture is a box whose clone tracks main at mainTip and holds
// heldSource, and a merge commit sha whose note is the given body.
func reattestFixture(t *testing.T, body string) (box interface{ Git(...string) string }, dir, sha, note, mainTip string) {
	t.Helper()
	_, b, first := noteFixture(t)
	holdSource(t, b)
	mainTip = first
	sha = b.Commit("the merge", "merged.txt", "merged\n")
	b.Git("notes", "--ref=warden", "add", "-m", body, sha)
	note = b.Git("notes", "--ref=warden", "list", sha)
	return b, b.Dir, sha, note, mainTip
}

var onMain = ports.NoteBase{Remote: "origin", Branch: "main"}

// The one-ref fix: a re-attested note verifies only with origin's default
// branch in the scratch repository, and that ref is the box's tracking ref
// as its tick fetched it: not the commit under test, not the box's HEAD.
func TestAReattestedNoteVerifiesAgainstTheWatchedBranchAsTheBoxFetchedIt(t *testing.T) {
	box, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})

	if v := w.VerifyNote(t.Context(), dir, sha, note, trusting); v.Skip() {
		t.Errorf("without the watched branch it verified: %+v", v)
	}
	v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, onMain)
	if !v.Skip() || !v.Reattested || v.ReattestedFrom != heldSource {
		t.Fatalf("with the watched branch: %+v", v)
	}
	if len(runner.base) != 1 || runner.base[0] != mainTip || runner.base[0] == sha {
		t.Errorf("origin's default branch named %q, want the box's origin/main %s", runner.base, mainTip)
	}
	if refs := box.Git("for-each-ref", "refs/remotes/origin/HEAD"); strings.Contains(refs, "kiln") {
		t.Errorf("the box's refs were written: %s", refs)
	}
}

// A branch the box does not track gets no ref: the note stays refused, and
// no other commit stands in for the branch.
func TestABranchTheBoxDoesNotTrackGetsNoRef(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, ports.NoteBase{Remote: "origin", Branch: "release"})
	if v.Skip() || len(runner.base) != 0 {
		t.Errorf("an untracked branch verified: %+v, base %q", v, runner.base)
	}
}

// A note without reattested_from is a run of its own and stands in exactly
// as today; one kiln cannot read counts as re-attested.
func TestANoteIsClassifiedFromItsSignedPayload(t *testing.T) {
	for name, c := range map[string]struct {
		body       string
		reattested bool
	}{
		"a run of its own":       {`{"signature":"s","commit_sha":"x"}`, false},
		"unreadable, but signed": {`"signature" but not json`, true},
	} {
		t.Run(name, func(t *testing.T) {
			_, dir, sha, note, _ := reattestFixture(t, c.body)
			w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
			for i, v := range []ports.ProvenanceResult{
				w.VerifyNote(t.Context(), dir, sha, note, trusting),
				w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, onMain),
			} {
				// One kiln can't read as a warden run record never skips,
				// with or without the branch (i).
				if v.Skip() == c.reattested || v.Reattested != c.reattested || v.ReattestedFrom != "" {
					t.Errorf("%+v (call %d), want skip %v, reattested %v", v, i, !c.reattested, c.reattested)
				}
			}
		})
	}
}

// A re-attested note warden refuses is still told as one: the box records
// or refuses it as a re-attestation, never as today's conflict.
func TestARefusedReattestedNoteIsStillClassified(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	v := w.VerifyNote(t.Context(), dir, sha, note, trusting)
	if v.Skip() || !v.Reattested || v.ReattestedFrom != heldSource {
		t.Errorf("%+v, want refused and told as re-attested", v)
	}
}

// The watched branch's tip, when the forge gave it, is the base warden
// judges against: never what the clone's tracking ref says. A tip the box
// does not hold is refused, warden unasked.
func TestTheForgesTipIsTheBase(t *testing.T) {
	_, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = sha
	if v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, base); !v.Skip() {
		t.Fatalf("%+v, want verified", v)
	}
	if len(runner.base) != 1 || runner.base[0] != sha || runner.base[0] == mainTip {
		t.Errorf("origin's default branch named %q, want the forge's tip %s", runner.base, sha)
	}
	base.Tip = strings.Repeat("f", 40)
	if v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, base); v.Skip() || len(runner.base) != 1 {
		t.Errorf("a tip the box doesn't hold: %+v, warden asked %d times", v, len(runner.base))
	}
}

// The tip warden judges against is read from its own checked bytes: a
// commit the box holds substituted under the tip's id is refused, warden
// unasked.
func TestASubstitutedTipIsRefused(t *testing.T) {
	box, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	box.(interface{ Substitute(string, string) }).Substitute(mainTip, sha)
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = mainTip
	if v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, base); v.Skip() || len(runner.base) != 0 {
		t.Errorf("a substituted tip: %+v, warden asked %d times", v, len(runner.base))
	}
}

// The tip must be a commit itself: a tag object under the tip's id, which
// names another commit, is refused, never peeled.
func TestATipThatIsNoCommitIsRefused(t *testing.T) {
	box, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	box.Git("tag", "-a", "-m", "not a commit", "t1", mainTip)
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem()}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = box.Git("rev-parse", "t1")
	if v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, base); v.Skip() || len(runner.base) != 0 {
		t.Errorf("a tag object as the tip: %+v, warden asked %d times", v, len(runner.base))
	}
}

// A re-attested note is told as one from its own bytes, also when the
// watched branch can't be placed: the refusal says why.
func TestANoteIsClassifiedWhenTheBaseCantBePlaced(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = strings.Repeat("f", 40)
	v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, base)
	if v.Skip() || !v.Reattested || v.ReattestedFrom != heldSource || !strings.Contains(v.Reason, "does not hold") {
		t.Errorf("%+v, want refused, told as re-attested, with the reason", v)
	}
}

// warden judges the note's staged bytes, the ones kiln reads too: an
// object the box's store swaps meanwhile changes neither.
func TestWardenAndKilnReadTheSameNoteBytes(t *testing.T) {
	box, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	box.Git("notes", "--ref=warden", "add", "-m", "unsigned", mainTip)
	unsigned := box.Git("notes", "--ref=warden", "list", mainTip)
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem()}
	runner.before = func() { box.(interface{ Substitute(string, string) }).Substitute(note, unsigned) }
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, onMain)
	if !v.Skip() || !v.Reattested || v.ReattestedFrom != heldSource {
		t.Errorf("%+v, want the staged bytes verified and classified", v)
	}
}

// Against a watched branch, warden reads a repository that borrows nothing
// from the box: the commit and the branch's tip are its own objects,
// fetched and checked.
func TestVerifyingOnABranchBorrowsNothing(t *testing.T) {
	_, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem()}
	var checked bool
	runner.seen = func(scratch string) {
		checked = true
		if _, err := os.Stat(filepath.Join(scratch, ".git", "objects", "info", "alternates")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the verifying repository borrows the box's objects (%v)", err)
		}
		for _, id := range []string{sha, mainTip, note} {
			if out, err := exec.CommandContext(t.Context(), "git", "-C", scratch, "cat-file", "-e", id).CombinedOutput(); err != nil {
				t.Errorf("%s is not the verifying repository's own: %s", id, out)
			}
		}
	}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = mainTip
	if v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, base); !v.Skip() || !checked {
		t.Errorf("%+v (warden asked: %v), want verified in its own repository", v, checked)
	}
}

// A box's clone named by a relative path is fetched from as that path, not
// from the verifying repository itself.
func TestVerifyingOnABranchTakesARelativeClonePath(t *testing.T) {
	_, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	t.Chdir(dir)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = mainTip
	if v := w.VerifyNoteOn(t.Context(), ".", sha, note, trusting, base); !v.Skip() {
		t.Errorf("%+v, want verified from the clone at .", v)
	}
}

// A note is told as a re-attestation by its own bytes, with no trust: an
// ordinary note is not one; one the box can't read counts as one.
func TestANoteIsToldByItsOwnBytes(t *testing.T) {
	_, dir, _, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	w := NewWarden(execx.NewSystem(), "warden", nil)
	if !w.NoteReattested(t.Context(), dir, note) {
		t.Error("a re-attested note is not told as one")
	}
	ordinary := strings.TrimSpace(gitOut(t, dir, "hash-object", "-w", "--stdin", `{"signature":"s"}`))
	if w.NoteReattested(t.Context(), dir, ordinary) {
		t.Error("an ordinary note is told as a re-attestation")
	}
	if !w.NoteReattested(t.Context(), dir, strings.Repeat("0", 40)) {
		t.Error("a note the box can't read is not counted as one")
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	in := args[len(args)-1]
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args[:len(args)-1]...)...)
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// A clone named through a link and "..": git's own reading of the path
// counts, not one cleaned by hand.
func TestVerifyingOnABranchTakesAPathThroughALink(t *testing.T) {
	_, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	sub := filepath.Join(filepath.Dir(dir), "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "l")
	if err := os.Symlink(sub, link); err != nil {
		t.Fatal(err)
	}
	through := link + "/../" + filepath.Base(dir)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = mainTip
	if v := w.VerifyNoteOn(t.Context(), through, sha, note, trusting, base); !v.Skip() {
		t.Errorf("%+v, want verified from the clone at %s", v, through)
	}
}

// stalledFetch is a git whose fetch answers only once its context ends.
type stalledFetch struct{ execx.Runner }

func (s stalledFetch) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if slices.Contains(c.Args, "fetch") {
		<-ctx.Done()
		return execx.Result{}, ctx.Err()
	}
	return s.Runner.Run(ctx, c)
}

// Bringing the history in is bounded: a fetch that stalls ends the
// verification, refused, and the full gate runs.
func TestAStalledFetchEndsTheVerification(t *testing.T) {
	_, dir, sha, note, mainTip := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	w := NewWarden(&wardenNeedingDefaultBranch{system: stalledFetch{execx.NewSystem()}}, "warden", []string{"trusted-key"})
	w.FetchTimeout = 50 * time.Millisecond
	base := onMain
	base.Tip = mainTip
	done := make(chan ports.ProvenanceResult, 1)
	go func() { done <- w.VerifyNoteOn(context.Background(), dir, sha, note, trusting, base) }()
	select {
	case v := <-done:
		if v.Skip() {
			t.Errorf("%+v, want refused", v)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled fetch held the verification")
	}
}

// A note warden would accept but whose bytes say it is a re-attestation
// is judged only against the watched branch, also through a tree or
// equivalent key. (The key is escaped, so the stand-in warden doesn't
// see it; kiln reads it as JSON does.)
func TestANoteToldAsReattestedNeverSkipsWithoutTheBranch(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","reattested\u005ffrom":"`+heldSource+`"}`)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	if v := w.VerifyNote(t.Context(), dir, sha, note, trusting); v.Skip() {
		t.Errorf("%+v, want refused", v)
	}
}

// A note larger than any warden note is refused before its bytes are
// read whole, and told as one kiln can't read.
func TestAnOversizedNoteIsRefusedUnread(t *testing.T) {
	_, b, mainTip := noteFixture(t)
	sha := b.Commit("the merge", "merged.txt", "merged\n")
	body := filepath.Join(t.TempDir(), "note")
	if err := os.WriteFile(body, []byte(`{"signature":"s","pad":"`+strings.Repeat("x", 2<<20)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b.Git("notes", "--ref=warden", "add", "-F", body, sha)
	dir, note := b.Dir, b.Git("notes", "--ref=warden", "list", sha)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	base := onMain
	base.Tip = mainTip
	if v := w.VerifyNoteOn(t.Context(), dir, sha, note, trusting, base); v.Skip() || !strings.Contains(v.Reason, "larger than") {
		t.Errorf("%+v, want refused for its size", v)
	}
	if !w.NoteReattested(t.Context(), dir, note) {
		t.Error("an oversized note is not counted as one kiln can't read")
	}
}

// The field is read one way only: a case variant JSON accepts says
// re-attestation too.
func TestACaseVariantFieldSaysReattestationToo(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","Reattested_From":"`+heldSource+`"}`)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	if v := w.VerifyNote(t.Context(), dir, sha, note, trusting); v.Skip() {
		t.Errorf("%+v, want refused", v)
	}
}

// An explicit null names the field all the same.
func TestANullReattestedFromSaysReattestationToo(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","Reattested_From":null}`)
	w := NewWarden(&wardenNeedingDefaultBranch{system: execx.NewSystem()}, "warden", []string{"trusted-key"})
	if v := w.VerifyNote(t.Context(), dir, sha, note, trusting); v.Skip() {
		t.Errorf("%+v, want refused", v)
	}
}

// Two spellings of the field name no source kiln can trust: it reads as a
// re-attestation whose source can't be read, every time.
func TestTwoSpellingsNameNoSource(t *testing.T) {
	_, dir, _, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`","Reattested_From":"`+strings.Repeat("c", 40)+`"}`)
	w := NewWarden(execx.NewSystem(), "warden", nil)
	for range 20 {
		if says, from := w.reattestedFrom(t.Context(), dir, note); !says || from != "" {
			t.Fatalf("says %v, from %q; want a re-attestation with no source", says, from)
		}
	}
}

// largestRead records the most bytes any git cat-file handed back whole.
type largestRead struct {
	execx.Runner
	most int
	// printed records the objects git cat-file -p was asked for.
	printed []string
}

func (l *largestRead) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	res, err := l.Runner.Run(ctx, c)
	if c.Name == "git" && slices.Contains(c.Args, "-p") {
		l.printed = append(l.printed, c.Args[len(c.Args)-1])
	}
	if c.Name == "git" && slices.Contains(c.Args, "cat-file") && len(res.Stdout) > l.most {
		l.most = len(res.Stdout)
	}
	return res, err
}

// A note's bytes are bounded while they are read, in one read: a large
// blob, or a small tag naming one, never comes back whole.
func TestANoteIsReadBoundedInOneRead(t *testing.T) {
	_, b, _ := noteFixture(t)
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", 2<<20)), 0o600); err != nil {
		t.Fatal(err)
	}
	blob := b.Git("hash-object", "-w", big)
	b.Git("tag", "-a", "bigtag", blob, "-m", "a tag of a large blob")
	tag := b.Git("rev-parse", "bigtag")
	for name, id := range map[string]string{"a large blob": blob, "a tag of one": tag} {
		t.Run(name, func(t *testing.T) {
			runner := &largestRead{Runner: execx.NewSystem()}
			w := NewWarden(runner, "warden", nil)
			if readable, _, _ := w.readReattested(t.Context(), b.Dir, id); readable {
				t.Error("read as a note")
			}
			if runner.most > maxNoteBytes {
				t.Errorf("a read handed back %d bytes, over %d", runner.most, maxNoteBytes)
			}
			// Its type and size say no before git is asked for its bytes.
			if slices.Contains(runner.printed, id) {
				t.Errorf("git was asked to print %s", id)
			}
		})
	}
}

// The same key twice names no source either.
func TestTheSameKeyTwiceNamesNoSource(t *testing.T) {
	_, dir, _, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`","reattested_from":"`+strings.Repeat("c", 40)+`"}`)
	w := NewWarden(execx.NewSystem(), "warden", nil)
	if says, from := w.reattestedFrom(t.Context(), dir, note); !says || from != "" {
		t.Errorf("says %v, from %q; want a re-attestation with no source", says, from)
	}
}

// stalledRead is a git whose cat-file never answers until its context
// ends: a pipe where an object should be.
type stalledRead struct{ execx.Runner }

func (s stalledRead) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if slices.Contains(c.Args, "cat-file") {
		<-ctx.Done()
		return execx.Result{}, ctx.Err()
	}
	return s.Runner.Run(ctx, c)
}

// Reading a note is bounded like the rest of a verification: a read that
// never answers ends, and the note counts as one kiln can't read.
func TestANoteReadThatNeverAnswersEnds(t *testing.T) {
	_, dir, _, note, _ := reattestFixture(t, `{"signature":"s"}`)
	w := NewWarden(stalledRead{execx.NewSystem()}, "warden", nil)
	w.VerifyTimeout = 50 * time.Millisecond
	done := make(chan bool, 1)
	go func() { done <- w.NoteReattested(context.Background(), dir, note) }()
	select {
	case says := <-done:
		if !says {
			t.Error("an unread note counts as ordinary")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled read held the verification")
	}
}

// One verification reads the note's bytes once from the box and once in
// its own repository: what it is told as, and whether it may skip, come
// from that one reading.
func TestAVerificationReadsTheNoteOnceInItsRepository(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","commit_sha":"x"}`)
	runner := &largestRead{Runner: &wardenNeedingDefaultBranch{system: execx.NewSystem()}}
	w := NewWarden(runner, "warden", []string{"trusted-key"})
	_ = w.VerifyNote(t.Context(), dir, sha, note, trusting)
	n := 0
	for _, id := range runner.printed {
		if id == note {
			n++
		}
	}
	if n != 2 {
		t.Errorf("read the note %d times, want twice: from the box, then once in its repository", n)
	}
}

// failSecondRead fails the second read of a note: warden has judged the
// staged note, and kiln can't read it back.
type failSecondRead struct {
	execx.Runner
	note  string
	reads int
}

func (f *failSecondRead) Run(ctx context.Context, c execx.Cmd) (execx.Result, error) {
	if c.Name == "git" && slices.Contains(c.Args, "-p") && c.Args[len(c.Args)-1] == f.note {
		f.reads++
		if f.reads == 2 {
			return execx.Result{}, errors.New("read failed")
		}
	}
	return f.Runner.Run(ctx, c)
}

// A note warden verified that kiln then can't read back is refused: it is
// never lent as an ordinary proof.
func TestANoteThatCantBeReadBackIsRefused(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","commit_sha":"x"}`)
	w := NewWarden(&failSecondRead{Runner: &wardenNeedingDefaultBranch{system: execx.NewSystem()}, note: note}, "warden", []string{"trusted-key"})
	if v := w.VerifyNote(t.Context(), dir, sha, note, trusting); v.Skip() {
		t.Errorf("%+v, want refused", v)
	}
}

// #422: the source note a re-attestation names (source_note) is in the
// scratch warden verifies in, copied from the box's clone: warden reads it,
// and a scratch against the watched branch borrows no objects.
func TestTheSourceNoteIsInTheScratchWardenVerifiesIn(t *testing.T) {
	_, b, first := noteFixture(t)
	b.Git("notes", "--ref=warden", "add", "-m", `{"signature":"s","commit_sha":"`+first+`"}`, first)
	source := b.Git("notes", "--ref=warden", "list", first)
	sha := b.Commit("the merge", "merged.txt", "merged\n")
	b.Git("notes", "--ref=warden", "add", "-m", `{"signature":"s","reattested_from":"`+first+`","source_note":"`+source+`"}`, sha)
	note := b.Git("notes", "--ref=warden", "list", sha)

	held := false
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem(), seen: func(dir string) {
		held = exec.Command("git", "-C", dir, "cat-file", "-e", source).Run() == nil
	}}
	v := NewWarden(runner, "warden", []string{"trusted-key"}).VerifyNoteOn(t.Context(), b.Dir, sha, note, trusting, onMain)
	if !v.Skip() || !held {
		t.Errorf("verified %+v, source note in the scratch %v: want both", v, held)
	}
}

// #422: a source note named once, as one full object id, is all kiln
// brings in; any other naming is refused before warden is asked.
func TestASourceNoteNamedAmissIsRefused(t *testing.T) {
	from, other := heldSource, strings.Repeat("c", 40)
	for name, field := range map[string]string{
		"not a full object id": `"source_note":"abc1234"`,
		"named twice":          `"source_note":"` + other + `","Source_Note":"` + other + `"`,
		"not a string":         `"source_note":7`,
		"held by no one":       `"source_note":"` + other + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+from+`",`+field+`}`)
			asked := false
			runner := &wardenNeedingDefaultBranch{system: execx.NewSystem(), before: func() { asked = true }}
			v := NewWarden(runner, "warden", []string{"trusted-key"}).VerifyNoteOn(t.Context(), dir, sha, note, trusting, onMain)
			if v.Skip() || !v.Reattested || asked || !strings.Contains(v.Reason, "source note") {
				t.Errorf("%+v, warden asked %v: want it refused for its source note, warden not asked", v, asked)
			}
		})
	}
}

// #422: a re-attestation's source commit (reattested_from) is fetched into
// the scratch from the box's clone, as a squash merge's source is reachable
// from neither the merge nor the branch; one the box does not hold is
// refused, and warden is not asked.
func TestTheSourceCommitIsFetchedFromTheBoxOrRefused(t *testing.T) {
	_, dir, sha, note, _ := reattestFixture(t, `{"signature":"s","reattested_from":"`+heldSource+`"}`)
	held := false
	runner := &wardenNeedingDefaultBranch{system: execx.NewSystem(), seen: func(scratch string) {
		held = exec.Command("git", "-C", scratch, "cat-file", "-e", heldSource+"^{commit}").Run() == nil
	}}
	v := NewWarden(runner, "warden", []string{"trusted-key"}).VerifyNoteOn(t.Context(), dir, sha, note, trusting, onMain)
	if !v.Skip() || !held {
		t.Errorf("verified %+v, source commit in the scratch %v: want both", v, held)
	}

	other := strings.Repeat("d", 40)
	_, dir, sha, note, _ = reattestFixture(t, `{"signature":"s","reattested_from":"`+other+`"}`)
	asked := false
	runner = &wardenNeedingDefaultBranch{system: execx.NewSystem(), before: func() { asked = true }}
	v = NewWarden(runner, "warden", []string{"trusted-key"}).VerifyNoteOn(t.Context(), dir, sha, note, trusting, onMain)
	if v.Skip() || !v.Reattested || asked || !strings.Contains(v.Reason, "source commit "+other[:7]) {
		t.Errorf("%+v, warden asked %v: want it refused for the source commit the box does not hold", v, asked)
	}
}
