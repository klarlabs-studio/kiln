package mcpsrv

import (
	"errors"
	"slices"
	"testing"
)

func TestRunsListsTheLedgerThroughStatus(t *testing.T) {
	f := &fake{exec: CommandResult{Stdout: `[{"id":"r1"}]`}}
	out, err := execTool(t.Context(), f, runsArgs(RunsInput{Limit: 5, Box: "auto"}))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"status", "--json", "--list=5", "--box=auto"}
	if !slices.Equal(f.execs[0], want) {
		t.Errorf("ran %q, want %q", f.execs[0], want)
	}
	if out.ExitCode != 0 || out.Result == nil {
		t.Errorf("out = %+v", out)
	}
}

func TestRunsBoundsTheLimit(t *testing.T) {
	if got := runsArgs(RunsInput{}); !slices.Contains(got, "--list=10") {
		t.Errorf("default limit: %q", got)
	}
	if got := runsArgs(RunsInput{Limit: 10000}); !slices.Contains(got, "--list=100") {
		t.Errorf("limit not capped: %q", got)
	}
}

// A value from the agent can never become a flag: flags are --name=value,
// and the one positional argument follows --.
func TestAValueCannotBecomeAFlag(t *testing.T) {
	args := verifyArgs(VerifyInput{Reference: "--key=attacker.pub", Policy: "p.yaml"})
	want := []string{"verify", "--json", "--policy=p.yaml", "--", "--key=attacker.pub"}
	if !slices.Equal(args, want) {
		t.Errorf("verify args = %q, want %q", args, want)
	}
}

func TestAFailedCommandIsAResultWithItsExitCode(t *testing.T) {
	f := &fake{exec: CommandResult{ExitCode: 2, Stdout: `{"verified":false}`, Stderr: "kiln: provenance chain incomplete\n"}}
	out, err := execTool(t.Context(), f, []string{"verify", "--json", "--", "img"})
	if err != nil {
		t.Fatalf("a verdict is not a protocol error: %v", err)
	}
	if out.ExitCode != 2 || out.Error == "" || out.Result == nil {
		t.Errorf("out = %+v", out)
	}
}

func TestAUsageErrorReachesTheAgent(t *testing.T) {
	f := &fake{exec: CommandResult{ExitCode: 64, Stderr: "kiln: --lines must be between 1 and 2000\n"}}
	_, err := execTool(t.Context(), f, []string{"box", "log"})
	var v *visible
	if !errors.As(err, &v) {
		t.Fatalf("err = %v, want a visible error", err)
	}
}

func TestTextOutputIsKeptAsText(t *testing.T) {
	f := &fake{exec: CommandResult{Stdout: "tick 1\n"}}
	out, err := execTool(t.Context(), f, boxLogArgs(BoxLogInput{Box: "app"}))
	if err != nil || out.Output != "tick 1\n" || out.Result != nil {
		t.Errorf("out = %+v, %v", out, err)
	}
	if want := []string{"box", "log", "--lines=200", "--box=app"}; !slices.Equal(f.execs[0], want) {
		t.Errorf("ran %q, want %q", f.execs[0], want)
	}
}

func TestPlanIsDoctorForOneCommit(t *testing.T) {
	got := planArgs(PlanInput{SHA: "abc", Ref: "refs/tags/v1.0.0"})
	want := []string{"doctor", "--config-only", "--sha=abc", "--ref=refs/tags/v1.0.0"}
	if !slices.Equal(got, want) {
		t.Errorf("plan args = %q, want %q", got, want)
	}
}

func TestStatusPassesTheBoxThrough(t *testing.T) {
	f := &fake{}
	srv := NewServer(f, "test")
	if _, ok := srv.GetTool("kiln_status"); !ok {
		t.Fatal("kiln_status not registered")
	}
	if _, err := f.Status(t.Context(), "", "auto"); err != nil || f.boxSel != "auto" {
		t.Errorf("box = %q", f.boxSel)
	}
}

// Every tool but kiln_run only reads. kiln_run is the one that can build,
// and it refuses push and tag without the operator's opt-in.
func TestEveryToolButRunIsReadOnly(t *testing.T) {
	for _, tool := range NewServer(&fake{}, "test").Tools() {
		ro := tool.Annotations != nil && tool.Annotations.ReadOnlyHint != nil && *tool.Annotations.ReadOnlyHint
		if tool.Name == "kiln_run" {
			if ro {
				t.Error("kiln_run builds; it must not claim to be read-only")
			}
			continue
		}
		if !ro {
			t.Errorf("%s is not marked read-only", tool.Name)
		}
	}
}

// kiln verify --bundle (#163) reaches the tool as a flag value like the rest.
func TestVerifyPassesTheBundle(t *testing.T) {
	args := verifyArgs(VerifyInput{Reference: "img@sha256:abc", Bundle: "/saved", TrustedRoot: "root.json"})
	if !slices.Contains(args, "--bundle=/saved") || args[len(args)-1] != "img@sha256:abc" {
		t.Errorf("verify args = %q", args)
	}
}
