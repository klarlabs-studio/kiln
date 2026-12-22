package cli

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.klarlabs.de/kiln/internal/domain/run"
	"go.klarlabs.de/kiln/internal/infrastructure/store"
)

func passedWith(status run.GateStatus) *run.Run {
	r := run.New("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "refs/heads/main", "push", false, "o/r")
	r.Succeed()
	r.GateStatus = status
	r.FinishedAt = r.StartedAt.Add(time.Minute)
	return r
}

// #343: a run says what the forge showed for warden's commit status after
// its gate, and that it did not change the verdict. Each line written out
// whole.
func TestStatusSaysWhatTheForgeShowedForTheGatesStatus(t *testing.T) {
	for name, c := range map[string]struct {
		status run.GateStatus
		want   string
	}{
		"success": {run.GateStatusSuccess, "status  warden's commit status on the forge: success"},
		"missing": {run.GateStatusMissing, "status  warden's commit status on the forge: missing " +
			"(recorded; it does not change the run's verdict)"},
		"pending": {run.GateStatusPending, "status  warden's commit status on the forge: pending, " +
			"as warden posts it for a partial gate (recorded; it does not change the run's verdict)"},
		"failure": {run.GateStatusFailure, "status  warden's commit status on the forge: failure " +
			"(recorded; it does not change the run's verdict)"},
		"unknown": {run.GateStatusUnknown, "status  warden's commit status on the forge: unknown, " +
			"kiln could not read it (recorded; it does not change the run's verdict)"},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			printStatus(IO{Out: &out, Err: &out}, passedWith(c.status))
			line := ""
			for l := range strings.SplitSeq(out.String(), "\n") {
				if strings.HasPrefix(l, "status ") {
					line = l
				}
			}
			if line != c.want {
				t.Errorf("status line:\n got %q\nwant %q", line, c.want)
			}
		})
	}
	var out bytes.Buffer
	printStatus(IO{Out: &out, Err: &out}, passedWith(""))
	if strings.Contains(out.String(), "\nstatus ") {
		t.Errorf("a run whose status was not looked for has a status line:\n%s", out.String())
	}
}

// The list marks a passing run whose status was not success, and only that.
func TestStatusListMarksAGateWhoseStatusIsNotSuccess(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	now := time.Now().UTC().Truncate(time.Second)
	for i, s := range []run.GateStatus{run.GateStatusMissing, run.GateStatusSuccess} {
		r := passedWith(s)
		r.ID, r.SHA = string(rune('a'+i)), strings.Repeat(string(rune('a'+i)), 40)
		r.StartedAt, r.FinishedAt = now.Add(-time.Duration(i+2)*time.Minute), now.Add(-time.Duration(i+1)*time.Minute)
		if err := ledger.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	text, errOut, code := capture(t, "status", "--list", "5")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	if !strings.Contains(text, "succeeded (status missing)") {
		t.Errorf("the missing status is not marked:\n%s", text)
	}
	if strings.Count(text, "(status ") != 1 {
		t.Errorf("want exactly one marked run:\n%s", text)
	}
}

// `kiln status --stats` counts the gates whose status kiln looked for, by
// what the forge showed: the number warden ADR 0015 asks for.
func TestStatusStatsCountsTheGatesStatus(t *testing.T) {
	repo := repoWith(t, "")
	ledger := store.NewFile(filepath.Join(repo.Dir, ".kiln", "state.json"))
	now := time.Now().UTC().Truncate(time.Second)
	for i, s := range []run.GateStatus{run.GateStatusSuccess, run.GateStatusSuccess, run.GateStatusMissing,
		run.GateStatusUnknown, ""} {
		r := passedWith(s)
		r.ID, r.SHA = string(rune('a'+i)), strings.Repeat(string(rune('a'+i)), 40)
		r.StartedAt, r.FinishedAt = now.Add(-time.Duration(i+2)*time.Minute), now.Add(-time.Duration(i+1)*time.Minute)
		if err := ledger.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	text, errOut, code := capture(t, "status", "--stats", "--window", "1h")
	if code != ExitOK {
		t.Fatalf("code %d: %s", code, errOut)
	}
	want := "  status     warden's commit status after 4 passing gates that post it: missing 1, success 2, unknown 1\n"
	if !strings.Contains(text, want) {
		t.Errorf("text lacks %q:\n%s", want, text)
	}

	out, _, _ := capture(t, "status", "--stats", "--window", "1h", "--json")
	var got struct {
		Looked int            `json:"gate_status_looked"`
		By     map[string]int `json:"gate_status"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.Looked != 4 || got.By["missing"] != 1 || got.By["success"] != 2 || got.By["unknown"] != 1 || len(got.By) != 3 {
		t.Errorf("json: looked %d, by %v", got.Looked, got.By)
	}
}
