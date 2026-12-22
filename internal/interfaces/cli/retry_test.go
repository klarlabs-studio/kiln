package cli

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

const fullSHA = "0123456789abcdef0123456789abcdef01234567"

// kiln retry writes one request for one box's repository and one full
// commit, where that box reads it (ADR 0018). Read back the way the box
// reads it, it is pending once.
func TestRetryWritesARequestTheBoxReads(t *testing.T) {
	repoWith(t, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := fakeBox(t, home, "app", "https://github.com/acme/app.git")

	out, errOut, code := capture(t, "retry", "--box", "app", "--sha", fullSHA, "--reason", "the disk was full")
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "requested: box app runs "+fullSHA+" again at its next tick, through every check") ||
		!strings.Contains(out, "valid 7 days") {
		t.Errorf("output does not say what happens next:\n%s", out)
	}

	box, err := boxRetries(envconfig.Env{}, dir+"/.kiln", nil)
	if err != nil || box == nil {
		t.Fatalf("boxRetries = %v, %v", box, err)
	}
	got, err := box.Pending("acme/app", time.Now())
	if err != nil || len(got) != 1 || got[0].Commit != fullSHA || got[0].Reason != "the disk was full" ||
		got[0].UID != os.Getuid() {
		t.Fatalf("the box reads %+v, %v", got, err)
	}
	if other, _ := box.Pending("acme/other", time.Now()); len(other) != 0 {
		t.Errorf("another repository's box would act on it: %+v", other)
	}
}

func TestRetryRefusesWhatItCannotStandBehind(t *testing.T) {
	repoWith(t, "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	fakeBox(t, home, "app", "https://github.com/acme/app.git")
	for name, args := range map[string][]string{
		"a short id":        {"retry", "--box", "app", "--sha", fullSHA[:12]},
		"no commit":         {"retry", "--box", "app"},
		"no box":            {"retry", "--sha", fullSHA},
		"an unknown box":    {"retry", "--box", "nope", "--sha", fullSHA},
		"an extra argument": {"retry", "--box", "app", "--sha", fullSHA, "more"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, code := capture(t, args...); code == ExitOK {
				t.Errorf("kiln %s succeeded", strings.Join(args, " "))
			}
		})
	}
}

// Where a request goes: the unit's directory and owner for a box on its own
// user; none for such a box installed before kiln retry (its own runs could
// write a default); the operator's own directory for a box running as the
// operator.
func TestRetryTarget(t *testing.T) {
	me := os.Getuid()
	unit := map[string]string{"KILN_RETRY_DIR": "/Library/Kiln/retry", "KILN_RETRY_UID": strconv.Itoa(me)}
	d, perm, err := retryTarget(boxInfo{Name: "app", User: "_kiln-app"}, unit, "/home/op/.config/kiln/retry")
	if err != nil || d.Path != "/Library/Kiln/retry" || d.UID != me || perm != 0o644 {
		t.Errorf("own user: %+v, %o, %v", d, perm, err)
	}
	if _, _, err := retryTarget(boxInfo{Name: "app", User: "_kiln-app"}, map[string]string{}, "/x"); err == nil ||
		!strings.Contains(err.Error(), "install it again") {
		t.Errorf("own user, installed before: %v", err)
	}
	other := map[string]string{"KILN_RETRY_DIR": "/Library/Kiln/retry", "KILN_RETRY_UID": strconv.Itoa(me + 1)}
	if _, _, err := retryTarget(boxInfo{Name: "app", User: "_kiln-app"}, other, "/x"); err == nil ||
		!strings.Contains(err.Error(), "only from uid") {
		t.Errorf("another operator's: %v", err)
	}
	d, perm, err = retryTarget(boxInfo{Name: "app"}, map[string]string{}, "/home/op/.config/kiln/retry")
	if err != nil || d.Path != "/home/op/.config/kiln/retry" || d.UID != me || perm != 0o600 {
		t.Errorf("as the operator: %+v, %o, %v", d, perm, err)
	}
}

// A reason that reached the ledger raw (the ledger is in the clone, which a
// run can write) is never printed raw: kiln status shows no reason in text,
// and --json escapes it.
func TestStatusNeverPrintsARawRetryReason(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	if err := ledger.Save(&run.Run{ID: "r1", SHA: fullSHA, Ref: "refs/heads/main", Event: "push",
		Phase: run.PhaseFailed, Cause: run.CauseEnvironment, Trigger: run.TriggerRequested,
		Retry: &run.RetryRequest{ID: "0123456789abcdef0123456789abcdef", Reason: "\x1b]0;pwned\a\x1b[31mred\nline"}}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"status"}, {"status", "--json"}, {"status", "--list"}} {
		out, errOut, _ := capture(t, args...)
		if strings.ContainsAny(out+errOut, "\x1b\a") {
			t.Errorf("kiln %s printed a raw control character:\n%q", strings.Join(args, " "), out+errOut)
		}
	}
}
