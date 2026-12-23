package provenance

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// statusPublishHelp is `warden status publish -h` as warden v0.50.0 prints
// it (internal/cli/cmd_status_publish.go), in Go's flag usage format.
const statusPublishHelp = `Usage of status publish:
  -commit string
    	the commit whose note the status mirrors (required)
  -key string
    	comma-separated trusted signer key(s) or fingerprint(s); the note must be signed by one. The roster in the checkout is never read
  -min-profile string
    	also require conformance to this compliance profile (permissive, standard, strict), as verify --min-profile does
  -remote string
    	the remote whose repository holds the note and gets the status; its fetch URL must name a forge repository (default "origin")
  -retired-key value
    	a retired signer, repeatable, pinned as <fingerprint>@<full commit id of its last_signed> (ADR 0014 §3, #503)
  -trusted-anchor string
    	the full id of the commit status: is read from, in place of the remote default branch's current tip; read hash-verified
`

const pinnedURL = "https://github.com/acme/app.git"

func statusWarden(f *execx.Fake) *Warden {
	w := NewWarden(f, "warden", []string{"SHA256:trusted"})
	w.RemoteURL = pinnedURL
	return w
}

// #200: a warden with status publish, on a box with its pinned remote and
// keys, can post; anything less cannot.
func TestCanPublishStatusNeedsTheCommandThePinnedRemoteAndKeys(t *testing.T) {
	for name, c := range map[string]struct {
		help string
		set  func(*Warden)
		want bool
	}{
		"warden v0.50.0":               {statusPublishHelp, nil, true},
		"a warden without the command": {"flag provided but not defined: -h\nUsage: warden <command>\n", nil, false},
		"no pinned remote":             {statusPublishHelp, func(w *Warden) { w.RemoteURL = "" }, false},
		"no pinned keys":               {statusPublishHelp, func(w *Warden) { w.TrustedKeys = nil }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := execx.NewFake().On("warden status publish -h", execx.Response{Stderr: c.help, ExitCode: 2})
			w := statusWarden(f)
			if c.set != nil {
				c.set(w)
			}
			if got := w.CanPublishStatus(t.Context()); got != c.want {
				t.Errorf("CanPublishStatus = %v, want %v", got, c.want)
			}
		})
	}
}

// pinnedOrigin is the clone's origin as git reports it: the box's pinned URL.
var pinnedOrigin = execx.Response{Stdout: pinnedURL + "\n"}

// The command names the commit, the remote by name (warden asks git for its
// URL), the pinned keys, retired ones included, and runs in the box's clone.
// Before it, kiln has checked that the name's URL is the pinned one.
func TestPublishStatusAsksWardenForThePinnedRemoteAndKeys(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f := execx.NewFake().
		On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
		On("git remote get-url -- origin", pinnedOrigin).
		On("git remote get-url --push --all -- origin", pinnedOrigin)
	w := statusWarden(f)
	w.RetiredKeys = []string{"SHA256:old@" + strings.Repeat("b", 40)}

	anchor := strings.Repeat("c", 40)
	if err := w.PublishStatus(t.Context(), "/box/clone", "origin", sha, anchor); err != nil {
		t.Fatalf("PublishStatus: %v", err)
	}
	c := f.Find("warden status publish --commit")
	if c == nil {
		t.Fatalf("warden status publish never ran: %s", f.Transcript())
	}
	want := []string{"status", "publish", "--commit", sha, "--remote", "origin", "--key", "SHA256:trusted",
		"--trusted-anchor", anchor, "--retired-key", "SHA256:old@" + strings.Repeat("b", 40)}
	if !slices.Equal(c.Args, want) || c.Dir != "/box/clone" {
		t.Errorf("ran %v in %s, want %v in /box/clone", c.Args, c.Dir, want)
	}
	if g := f.Find("git remote get-url -- origin"); g == nil || g.Dir != "/box/clone" {
		t.Errorf("did not check the remote's URL in the clone: %s", f.Transcript())
	}
}

// A clone whose remote no longer names the pinned repository is refused
// before warden runs: an untrusted run can rewrite the clone's remotes
// (#236), and warden would read the note from, and post the status to,
// wherever the name points. The URL never reaches the error: an https
// remote can carry a token.
func TestARemoteThatIsNotThePinnedOneIsRefusedBeforeWardenRuns(t *testing.T) {
	for name, resp := range map[string]execx.Response{
		"another repository":      {Stdout: "https://x-access-token:SECRET@github.com/evil/app.git\n"},
		"no such remote":          {Stderr: "error: No such remote 'origin'", ExitCode: 2},
		"an empty answer":         {Stdout: "\n"},
		"the pinned URL, altered": {Stdout: pinnedURL + "/\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f := execx.NewFake().
				On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
				On("git remote get-url -- origin", resp).
				On("git remote get-url --push --all -- origin", pinnedOrigin)
			err := statusWarden(f).PublishStatus(t.Context(), "/box/clone", "origin", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
			if !errors.Is(err, ports.ErrStatusUnpublished) {
				t.Fatalf("err = %v, want ErrStatusUnpublished", err)
			}
			if f.Ran("warden status publish --commit") {
				t.Error("warden ran against a remote that is not the pinned one")
			}
			if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "evil") {
				t.Errorf("the error repeats the clone's URL: %v", err)
			}
		})
	}
}

// The clone's URL is compared as the box compares remotes: canonicalized,
// so an equivalent spelling of the pinned URL is the pinned remote.
func TestTheRemotesURLIsComparedCanonically(t *testing.T) {
	f := execx.NewFake().
		On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
		On("git remote get-url -- origin", execx.Response{Stdout: "git@github.com:acme/app.git\n"}).
		On("git remote get-url --push --all -- origin", execx.Response{Stdout: "git@github.com:acme/app.git\n"})
	w := statusWarden(f)
	w.Canonical = func(u string) string {
		if u == "git@github.com:acme/app.git" {
			return pinnedURL
		}
		return u
	}
	if err := w.PublishStatus(t.Context(), "/box/clone", "origin", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""); err != nil {
		t.Fatalf("PublishStatus: %v", err)
	}
}

// A refusal is ErrStatusUnpublished, and none of warden's words reach the
// error, which a run records (#56).
func TestAStatusWardenRefusedIsUnpublishedWithoutWardensWords(t *testing.T) {
	f := execx.NewFake().
		On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
		On("git remote get-url -- origin", pinnedOrigin).
		On("git remote get-url --push --all -- origin", pinnedOrigin).
		On("warden status publish --commit", execx.Response{Stderr: "warden: refused: https://x-access-token:SECRET@github.com/acme/app", ExitCode: 1})
	err := statusWarden(f).PublishStatus(t.Context(), "/box/clone", "origin", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
	if !errors.Is(err, ports.ErrStatusUnpublished) {
		t.Fatalf("err = %v, want ErrStatusUnpublished", err)
	}
	if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "refused:") {
		t.Errorf("the error carries warden's words: %v", err)
	}
	if !strings.Contains(err.Error(), "exited 1") {
		t.Errorf("the error does not say how it ended: %v", err)
	}
}

// A box that cannot ask runs nothing but the usage, and says so.
func TestPublishStatusOnABoxThatCannotRunsNothing(t *testing.T) {
	f := execx.NewFake().
		On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
		On("git remote get-url -- origin", pinnedOrigin).
		On("git remote get-url --push --all -- origin", pinnedOrigin)
	w := statusWarden(f)
	w.RemoteURL = ""
	if err := w.PublishStatus(t.Context(), "/box/clone", "origin", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""); !errors.Is(err, ports.ErrStatusUnpublished) {
		t.Errorf("err = %v, want ErrStatusUnpublished", err)
	}
	if f.Ran("warden status publish --commit") {
		t.Error("ran status publish without a pinned remote")
	}
}

// #200 review C: the push goes wherever the clone's push URLs point, which
// can differ from its fetch URL. Every one of them must be the pinned
// repository, or the remote is refused, and the URLs are never repeated.
func TestAPushURLThatIsNotThePinnedOneIsRefused(t *testing.T) {
	for name, resp := range map[string]execx.Response{
		"another repository":         {Stdout: "https://x-access-token:SECRET@github.com/evil/app.git\n"},
		"the pinned one and another": {Stdout: pinnedURL + "\nhttps://github.com/evil/app.git\n"},
		"an empty answer":            {Stdout: "\n"},
		"git could not say":          {Stderr: "error: No such remote 'origin'", ExitCode: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := execx.NewFake().
				On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
				On("git remote get-url -- origin", pinnedOrigin).
				On("git remote get-url --push --all -- origin", resp)
			w := statusWarden(f)
			err := w.PinnedRemote(t.Context(), "/box/clone", "origin")
			if !errors.Is(err, ports.ErrStatusUnpublished) {
				t.Fatalf("PinnedRemote = %v, want ErrStatusUnpublished", err)
			}
			if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "evil") {
				t.Errorf("the error repeats the clone's URL: %v", err)
			}
			if err := w.PublishStatus(t.Context(), "/box/clone", "origin", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", ""); !errors.Is(err, ports.ErrStatusUnpublished) {
				t.Errorf("PublishStatus = %v, want ErrStatusUnpublished", err)
			}
			if f.Ran("warden status publish --commit") {
				t.Error("warden ran against a push URL that is not the pinned one")
			}
		})
	}
}

// The pinned clone passes, fetch and push URLs alike, and the check runs in
// the clone.
func TestThePinnedRemotePasses(t *testing.T) {
	f := execx.NewFake().
		On("git remote get-url -- origin", pinnedOrigin).
		On("git remote get-url --push --all -- origin", execx.Response{Stdout: pinnedURL + "\n" + pinnedURL + "\n"})
	if err := statusWarden(f).PinnedRemote(t.Context(), "/box/clone", "origin"); err != nil {
		t.Fatalf("PinnedRemote: %v", err)
	}
	if g := f.Find("git remote get-url --push --all -- origin"); g == nil || g.Dir != "/box/clone" {
		t.Errorf("did not check the push URLs in the clone: %s", f.Transcript())
	}
}

// #200 review E: without an anchor warden reads the default branch's tip
// itself, and is given none; an anchor that is not a full commit id is
// refused before warden runs.
func TestTheAnchorIsGivenOnlyAsAFullCommitID(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newFake := func() *execx.Fake {
		return execx.NewFake().
			On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
			On("git remote get-url -- origin", pinnedOrigin).
			On("git remote get-url --push --all -- origin", pinnedOrigin)
	}
	f := newFake()
	if err := statusWarden(f).PublishStatus(t.Context(), "/box/clone", "origin", sha, ""); err != nil {
		t.Fatalf("PublishStatus: %v", err)
	}
	if c := f.Find("warden status publish --commit"); c == nil || slices.Contains(c.Args, "--trusted-anchor") {
		t.Errorf("without an anchor: %s", f.Transcript())
	}
	for _, anchor := range []string{"main", "HEAD", strings.Repeat("c", 39), "--key=x" + strings.Repeat("c", 33)} {
		f := newFake()
		if err := statusWarden(f).PublishStatus(t.Context(), "/box/clone", "origin", sha, anchor); !errors.Is(err, ports.ErrStatusUnpublished) {
			t.Errorf("anchor %q: err = %v, want ErrStatusUnpublished", anchor, err)
		}
		if f.Ran("warden status publish --commit") {
			t.Errorf("anchor %q: warden ran", anchor)
		}
	}
}
