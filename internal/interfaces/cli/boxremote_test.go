package cli

import (
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/gittest"
)

// #220 re-review B1': a box's trusted decisions ask the URL the operator
// installed it with, never the clone's configuration at boot. Install reads
// the clone's URL once, with the operator there to see it, and records it in
// the unit; a URL exported in the installing shell wins.
func TestBoxInstallRecordsTheRemoteURL(t *testing.T) {
	repo := gittest.New(t)
	repo.Commit("first", "app.txt", "one\n")
	repo.Git("remote", "add", "origin", "git@github.com:klarlabs-studio/kiln.git")

	a, err := newAgent(repo.Dir, 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	io, _ := captureIO()
	a.recordRemoteURL(t.Context(), io)
	const want = "https://github.com/klarlabs-studio/kiln.git"
	if !plistHas(a.plist(), "KILN_REMOTE_URL", want) || !serviceHas(a.service(), "KILN_REMOTE_URL", want) {
		t.Errorf("the unit does not record KILN_REMOTE_URL=%s:\n%s", want, a.plist())
	}

	t.Setenv("KILN_REMOTE_URL", "https://git.example/o/r.git")
	a, err = newAgent(repo.Dir, 5*time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	a.recordRemoteURL(t.Context(), io)
	if !plistHas(a.plist(), "KILN_REMOTE_URL", "https://git.example/o/r.git") {
		t.Errorf("the shell's KILN_REMOTE_URL did not win:\n%s", a.plist())
	}
}
