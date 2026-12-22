package retryreq

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	repo   = "klarlabs-studio/kiln"
	commit = "0123456789abcdef0123456789abcdef01234567"
)

var now = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

// box is a retry directory owned by this test's uid, the operator's here,
// and the box state the consumed ids go to.
func box(t *testing.T) *Dir {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "retry")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &Dir{Path: dir, UID: os.Getuid(), Consumed: filepath.Join(t.TempDir(), "consumed.json")}
}

func ids(t *testing.T, d *Dir) []string {
	t.Helper()
	got, err := d.Pending(repo, now)
	if err != nil {
		t.Fatalf("Pending: %v", err)
	}
	var out []string
	for _, r := range got {
		out = append(out, r.Commit+" "+r.Reason)
	}
	return out
}

// A request written by kiln retry is read back: one repository, one full
// commit, its reason, when, and the uid that owns the file.
func TestARequestIsWrittenAndReadBack(t *testing.T) {
	d := box(t)
	id, err := d.Write(repo, commit, "disk was full", now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.Pending(repo, now)
	if err != nil || len(got) != 1 {
		t.Fatalf("Pending = %+v, %v", got, err)
	}
	r := got[0]
	if r.ID != id || r.Repository != repo || r.Commit != commit || r.Reason != "disk was full" ||
		!r.RequestedAt.Equal(now.Add(-time.Minute)) || r.UID != os.Getuid() {
		t.Errorf("request = %+v", r)
	}
	info, _ := os.Stat(filepath.Join(d.Path, id+".json"))
	if info.Mode().Perm() != 0o600 {
		t.Errorf("request mode %v, want 0600", info.Mode().Perm())
	}
}

func TestWriteRefusesWhatABoxWouldNotTrust(t *testing.T) {
	d := box(t)
	for _, c := range []struct{ repo, commit string }{
		{repo, "0123456"},               // short
		{repo, strings.Repeat("g", 40)}, // not hex
		{repo, strings.Repeat("a", 41)}, // neither length
		{"", commit},                    // no repository
		{repo, strings.ToUpper(commit)}, // git writes ids in lower case
	} {
		if _, err := d.Write(c.repo, c.commit, "x", now); err == nil {
			t.Errorf("Write(%q, %q) accepted", c.repo, c.commit)
		}
	}
	if _, err := d.Write(repo, strings.Repeat("a", 64), "sha-256 ids are full too", now); err != nil {
		t.Errorf("a SHA-256 id refused: %v", err)
	}
}

// Used once: a consumed request is never pending again, and another
// repository's request is not this box's.
func TestARequestIsUsedOnceAndOnlyByItsRepository(t *testing.T) {
	d := box(t)
	id, _ := d.Write(repo, commit, "once", now)
	if _, err := d.Write("other/repo", commit, "not ours", now); err != nil {
		t.Fatal(err)
	}
	if got := ids(t, d); len(got) != 1 || got[0] != commit+" once" {
		t.Fatalf("pending = %q", got)
	}
	if err := d.Consume(id, now); err != nil {
		t.Fatal(err)
	}
	if got := ids(t, d); len(got) != 0 {
		t.Errorf("a consumed request is pending again: %q", got)
	}
}

// Only a fresh request counts: one older than a week, or dated ahead, is
// ignored.
func TestAStaleOrFutureRequestIsIgnored(t *testing.T) {
	d := box(t)
	_, _ = d.Write(repo, commit, "stale", now.Add(-MaxAge-time.Minute))
	_, _ = d.Write(repo, commit, "future", now.Add(10*time.Minute))
	_, _ = d.Write(repo, commit, "fresh", now.Add(-MaxAge+time.Minute))
	if got := ids(t, d); len(got) != 1 || got[0] != commit+" fresh" {
		t.Errorf("pending = %q, want only the fresh one", got)
	}
}

// The box trusts a request only as the ADR says: anything else is
// skipped, never acted on.
func TestAnUntrustworthyFileIsSkipped(t *testing.T) {
	good := func(t *testing.T, d *Dir) string {
		t.Helper()
		id, err := d.Write(repo, commit, "good", now)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(d.Path, id+".json")
	}
	raw := func(fields map[string]any) []byte {
		b, _ := json.Marshal(fields)
		return b
	}
	valid := map[string]any{"id": strings.Repeat("a", 32), "repository": repo, "commit": commit,
		"reason": "r", "requested_at": now.Format(time.RFC3339)}
	for name, plant := range map[string]func(t *testing.T, d *Dir){
		"a symlink to a request": func(t *testing.T, d *Dir) {
			src := good(t, d)
			moved := filepath.Join(t.TempDir(), "elsewhere.json")
			if err := os.Rename(src, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, src); err != nil {
				t.Fatal(err)
			}
		},
		"a hard link": func(t *testing.T, d *Dir) {
			src := good(t, d)
			if err := os.Link(src, filepath.Join(t.TempDir(), "second")); err != nil {
				t.Fatal(err)
			}
		},
		"group-writable": func(t *testing.T, d *Dir) {
			if err := os.Chmod(good(t, d), 0o620); err != nil {
				t.Fatal(err)
			}
		},
		"a directory named like one": func(t *testing.T, d *Dir) {
			if err := os.Mkdir(filepath.Join(d.Path, strings.Repeat("b", 32)+".json"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
		"a name that is not an id": func(t *testing.T, d *Dir) {
			if err := os.WriteFile(filepath.Join(d.Path, "retry.json"), raw(valid), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"a file whose id is not its name": func(t *testing.T, d *Dir) {
			if err := os.WriteFile(filepath.Join(d.Path, strings.Repeat("c", 32)+".json"), raw(valid), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"an unknown field": func(t *testing.T, d *Dir) {
			f := map[string]any{"skip_gate": true}
			for k, v := range valid {
				f[k] = v
			}
			if err := os.WriteFile(filepath.Join(d.Path, strings.Repeat("a", 32)+".json"), raw(f), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"too large": func(t *testing.T, d *Dir) {
			f := map[string]any{}
			for k, v := range valid {
				f[k] = v
			}
			f["reason"] = strings.Repeat("x", MaxSize)
			if err := os.WriteFile(filepath.Join(d.Path, strings.Repeat("a", 32)+".json"), raw(f), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := box(t)
			plant(t, d)
			if got := ids(t, d); len(got) != 0 {
				t.Errorf("acted on %q", got)
			}
		})
	}
}

// A directory the box cannot trust is refused whole: not the operator's,
// writable by others, or a link.
func TestAnUntrustworthyDirectoryIsRefused(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, d *Dir){
		"another uid's": func(_ *testing.T, d *Dir) { d.UID = os.Getuid() + 1 },
		"group-writable": func(t *testing.T, d *Dir) {
			if err := os.Chmod(d.Path, 0o770); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, d *Dir) {
			link := filepath.Join(t.TempDir(), "retry")
			if err := os.Symlink(d.Path, link); err != nil {
				t.Fatal(err)
			}
			d.Path = link
		},
		"under a writable parent": func(t *testing.T, d *Dir) {
			parent := filepath.Join(t.TempDir(), "open")
			if err := os.Mkdir(parent, 0o777); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, 0o777); err != nil {
				t.Fatal(err)
			}
			d.Path = filepath.Join(parent, "retry")
			if err := os.Mkdir(d.Path, 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := box(t)
			_, _ = d.Write(repo, commit, "x", now)
			setup(t, d)
			if got, err := d.Pending(repo, now); err == nil || len(got) != 0 {
				t.Errorf("Pending = %+v, %v; want the directory refused", got, err)
			}
		})
	}
}

// No directory means no requests, not an error: the box never creates it.
func TestNoDirectoryIsNoRequest(t *testing.T) {
	d := box(t)
	d.Path = filepath.Join(t.TempDir(), "absent")
	if got, err := d.Pending(repo, now); err != nil || len(got) != 0 {
		t.Errorf("Pending = %+v, %v", got, err)
	}
	if _, err := os.Stat(d.Path); err == nil {
		t.Error("reading created the directory")
	}
}

func TestConsumedIdsAreForgottenAfterTheyExpire(t *testing.T) {
	d := box(t)
	if err := d.Consume("old", now.Add(-MaxAge-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := d.Consume("new", now); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(d.Consumed)
	if strings.Contains(string(raw), `"old"`) || !strings.Contains(string(raw), `"new"`) {
		t.Errorf("consumed = %s", raw)
	}
}

// The reason is free text, and on a box that runs as the operator a gate may
// have written the file (#322 review). kiln retry refuses one that is not a
// short single line, and the box reads any as one, with no control or
// format character, so no log, status line or terminal gets it raw.
func TestTheReasonIsOneCleanLine(t *testing.T) {
	d := box(t)
	for _, bad := range []string{"\x1b[31mred\x1b[0m", "two\nlines", "a\rb", "bell\a", "rtl\u202eoverride",
		strings.Repeat("x", MaxReason+1)} {
		if _, err := d.Write(repo, commit, bad, now); err == nil {
			t.Errorf("Write accepted the reason %q", bad)
		}
	}
	id := strings.Repeat("d", 32)
	planted := `{"id":"` + id + `","repository":"` + repo + `","commit":"` + commit +
		`","reason":"\u001b]0;pwned\u0007ok\nsecond line \u202e","requested_at":"` + now.Format(time.RFC3339) + `"}`
	if err := os.WriteFile(filepath.Join(d.Path, id+".json"), []byte(planted), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := d.Pending(repo, now)
	if err != nil || len(got) != 1 {
		t.Fatalf("Pending = %+v, %v", got, err)
	}
	if r := got[0].Reason; strings.ContainsAny(r, "\x1b\a\n\r\u202e") || !strings.Contains(r, "ok") {
		t.Errorf("reason read as %q", r)
	}
}
