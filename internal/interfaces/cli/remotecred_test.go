package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A box whose clone's origin carries a token would hand it to git in argv,
// which every user on the machine can read (#288 review). kiln refuses to
// boot instead: doctor, status and run name the setting, and the token
// reaches no git command line, no output and no log.
func TestATokenInTheRemoteURLNeverReachesArgvOutputOrLogs(t *testing.T) {
	const token = "ghp_TOKENTOKENTOKENTOKEN"
	repo := repoWith(t, `apiVersion: kiln.klarlabs.de/v1
kind: Pipeline
on:
  push: [prove]
prove: {from: warden}
`)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	repo.Git("remote", "add", "origin", "https://x-access-token:"+token+"@github.com/acme/app.git")

	// Every git command kiln runs, as it runs it, logged before the real
	// git does it.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	argv := filepath.Join(t.TempDir(), "argv.log")
	bin := t.TempDir()
	wrapper := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + argv + "\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, args := range [][]string{
		{"doctor"},
		{"status"},
		{"run", "--sha", "HEAD", "--event", "push", "--ref", "refs/heads/main", "--quiet"},
	} {
		out, errOut, code := capture(t, args...)
		if code == ExitOK {
			t.Errorf("kiln %s booted with a token in the remote URL", args[0])
		}
		if !strings.Contains(errOut, "remote origin carries a credential") {
			t.Errorf("kiln %s does not name the setting:\n%s", args[0], errOut)
		}
		if strings.Contains(out+errOut, token) {
			t.Errorf("kiln %s printed the token:\n%s%s", args[0], out, errOut)
		}
	}
	logged, _ := os.ReadFile(argv)
	if len(logged) == 0 {
		t.Fatal("no git command was logged: the test proves nothing about argv")
	}
	if strings.Contains(string(logged), token) {
		t.Errorf("the token reached a git command line:\n%s", logged)
	}
	if box, _ := os.ReadFile(filepath.Join(repo.Dir, ".kiln", "box.log")); strings.Contains(string(box), token) {
		t.Error("the token reached the box log")
	}
}
