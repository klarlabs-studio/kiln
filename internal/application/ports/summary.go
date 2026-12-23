package ports

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/domain/run"
)

// TaskName is the check name for one task.
//
// One check per task rather than one for all of them, because a check is the
// unit branch protection can require and the unit a reader scans. "Kiln /
// Tasks failed" tells somebody to go read a log; "Kiln / sarif" tells them
// which thing broke without leaving the pull request.
func TaskName(task string) string { return "Kiln / " + task }

// TaskSummary renders the body of a task's check.
func TaskSummary(err error, tolerated bool, output string) (Conclusion, string, string) {
	body := strings.TrimSpace(output)
	if body != "" {
		body = "```\n" + body + "\n```"
	}

	switch {
	case err == nil:
		return ConclusionSuccess, "task passed", body
	case errors.Is(err, ErrNotApplicable):
		return notApplicableSummary(err, body)
	case tolerated:
		// ConclusionNeutral, not failure: the pipeline was told this one may fail. A red
		// check for something the author declared advisory is how a wall of
		// red gets ignored.
		return ConclusionNeutral, "task failed (tolerated)", body
	default:
		return ConclusionFailure, "task failed", body
	}
}

// notApplicableSummary renders a task the commit predates.
//
// Still a failure conclusion, and deliberately. Skipped and neutral both
// satisfy a required check — skipped as a check run, success as the commit
// status fallback — so a pull request based on a commit from before the
// script existed would merge without the check ever having run. Kiln fails
// closed everywhere else. What changes is the box's side: the run does not
// fail and the commit is not retried, because nothing on the box can help.
// The red stays for the reviewer, with a title that says why.
func notApplicableSummary(err error, output string) (Conclusion, string, string) {
	title := "not applicable: this commit predates what the task runs"
	var na *NotApplicableError
	if errors.As(err, &na) && na.Path != "" {
		title = "not applicable: this commit predates " + na.Path
	}
	body := "```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```\n\n" +
		"The task did not run: the file it calls is not in this commit or its history. " +
		"Rebase onto a commit that has it, or remove the task from the pipeline."
	if output != "" {
		body += "\n\n" + output
	}
	return ConclusionFailure, title, body
}

// unpublishedRecovery is what a reader of a provenance-unpublished check needs
// to know: that nothing is required of the author, when it resolves itself,
// and the one case that needs a human.
const unpublishedRecovery = "The change passed the gate. Its warden note was written on the build box but " +
	"did not reach the remote, so nobody else can verify it and the gate's own status was not posted.\n\n" +
	"Kiln retries on its own, on its usual backoff (15 minutes, doubling to hourly): the retry re-runs " +
	"the gate, warden publishes the note and posts its status, and this check turns green.\n\n" +
	"If the retries keep failing with a non-fast-forward or a notes merge conflict, the box and the remote " +
	"hold different notes for the same commit. Reconcile refs/notes/warden in the box's clone " +
	"(see docs/operating.md, \"Provenance not published\"); the next retry completes."

// statusUnpublishedRecovery is what a reader of a republish whose warden
// status did not land needs (#200).
const statusUnpublishedRecovery = "The change passed the gate in an earlier run, and its signed warden note is " +
	"on the remote. Warden could not post its own status for it (`warden status publish`); its reason is " +
	"in the box's log.\n\n" +
	"Kiln does not republish this commit again: its next attempt runs the gate, whose run posts the " +
	"status, and this check turns green."

// statusUnconfirmedRecovery is added where the forge shows the status as
// success nonetheless (warden ADR 0015 §2.3).
const statusUnconfirmedRecovery = "The forge shows warden's status as success for this commit nonetheless, " +
	"and warden did not confirm it. If the note on the remote changed while warden posted it, and " +
	"warden's correction did not land, that success is stale: it no longer stands for the note. Kiln " +
	"never posts that status itself. A passing gate run posts it again; if the gate fails, replace it by hand."

// hostFailedRecovery is what a reader of a check the host failed needs.
const hostFailedRecovery = "The gate failed because the build machine did: its disk was full, the container " +
	"runtime's disk was read-only, or the docker daemon could not be reached. Nothing was learnt about this " +
	"commit. Kiln retries it on the box's usual backoff (15 minutes, doubling to hourly), not after a day, " +
	"and the check turns green once the gate passes. If it keeps coming back, fix the machine: free disk, " +
	"restart Docker. See docs/operating.md, \"Inconclusive: the build host failed\"."

// oversubscribedRecovery is what a reader of an inconclusive check needs to
// know: that nothing is required of the author, and when it resolves itself.
const oversubscribedRecovery = "The gate failed while the build machine was running more work than it has " +
	"cores for. At that load, timeouts in the gate fire whether or not the change is sound, so this " +
	"result says nothing about the change.\n\n" +
	"Kiln retries on its own, on its usual backoff (15 minutes, doubling to hourly), and this check " +
	"turns green once the gate passes. If it keeps coming back inconclusive, the machine is " +
	"persistently overloaded: see docs/operating.md, \"Inconclusive: the machine was oversubscribed\". " +
	"If the gate itself takes a quiet machine past the threshold, kiln stops retrying after " +
	"a few runs and says so."

// selfOversubscribedRecovery is what a reader of a check kiln stopped
// retrying needs: that the load was the gate's own, that retrying cannot
// help, and what can (#211).
const selfOversubscribedRecovery = "In several runs in a row of this commit, the gate's own processes used most " +
	"of the build machine's CPU while its load went past the oversubscription threshold. The load is " +
	"most likely the gate's own, so a retry recreates it, and the result still says nothing about the " +
	"change.\n\n" +
	"Kiln now retries this commit only once a day. Cap the gate's parallelism: GOMAXPROCS and " +
	"`go test -p` for Go, a test runner's worker count, or `parallel: false` in the warden config, " +
	"then push. A new commit, or a change to kiln, its tools or the pipeline, is gated again. " +
	"To retry this commit as it is, run `kiln run --ref <ref>` on the box. " +
	"See docs/operating.md, \"Inconclusive: the gate oversubscribes the machine by itself\"."

// ReusedProofTitle is the prove check's title when another commit's proof
// stands for this one (#191): the check names the commit that was proven, so
// nobody reads it as this commit's own gate.
func ReusedProofTitle(proven string) string {
	return "gate satisfied by the proof of " + run.ShortSHA(proven) + " (identical tree)"
}

// ProveSummary renders the body of the prove check.
//
// The check is public on the pull request, so it shows what kiln concluded
// and never what a command printed (#56, #307): every error is rendered
// WithoutOutput, and reason is built the same way where it is made. The
// output is in the box's log.
func ProveSummary(skipped bool, reason string, err error) (Conclusion, string, string) {
	switch {
	case errors.Is(err, ErrStatusUnpublished):
		// Red, like an unpublished note: a required warden status is
		// missing, or may not stand for the note. The title says the change
		// is fine; the body says what is wrong and what happens next (#200).
		body := "```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```\n\n" + statusUnpublishedRecovery
		if errors.Is(err, ErrStatusUnconfirmed) {
			body += "\n\n" + statusUnconfirmedRecovery
		}
		return ConclusionFailure, "gate passed, warden's status not posted", body
	case errors.Is(err, ErrProvenanceUnpublished):
		// A failure, not a success with a footnote. The change passed, but a
		// green check here would repeat #79: the commit reads as ungated
		// everywhere but this box, and branch protection waits on a gate
		// status nobody is going to post. The title says the change is fine;
		// the body says what is wrong and what happens next.
		return ConclusionFailure, "gate passed, provenance not published",
			"```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```\n\n" + unpublishedRecovery
	case errors.Is(err, ErrSelfOversubscribed):
		// Still red, for the same reason as below. The title moves the blame
		// from the machine to the gate's own parallelism.
		return ConclusionFailure, "gate inconclusive: the gate oversubscribes the machine by itself",
			"```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```\n\n" + selfOversubscribedRecovery
	case errors.Is(err, ErrOversubscribed):
		// Red, like every commit that has not passed; ConclusionNeutral would
		// post a success commit status. What changes is the claim: the gate
		// ran, but on a machine too busy for its result to mean anything.
		return ConclusionFailure, "gate inconclusive: the machine was oversubscribed",
			"```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```\n\n" + oversubscribedRecovery
	case errors.Is(err, ErrHostFailed):
		// Red for the same reason (#298): the gate ran, and the machine
		// under it failed, so the result says nothing about the change.
		// The cause, not err.Error(): the error wraps the gate's exit, whose
		// text ends in what the gate printed.
		said := ErrHostFailed.Error()
		var hf HostFailure
		if errors.As(err, &hf) {
			said += ": " + hf.HostCause()
		}
		return ConclusionFailure, "gate inconclusive: the build host failed",
			"```\n" + said + "\n```\n\n" + hostFailedRecovery
	case errors.Is(err, ErrGateKilled):
		// Red, for the same reason as below: a gate that reached no verdict
		// has not passed. What it says is that nothing judged the change
		// (#332). The error holds the command and the signal, never what
		// warden printed.
		return ConclusionFailure, "gate inconclusive: warden was killed",
			"```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```\n\n" + killedRecovery
	case errors.Is(err, ErrToolMissing), errors.Is(err, ErrGateUnavailable):
		// Still a failure conclusion, and deliberately: a commit whose gate
		// never ran has not been gated, and ConclusionNeutral posts as a
		// *success* commit status — which would show an unverified commit
		// green. What changes is the claim, not the colour. "gate failed"
		// tells an author their change is bad; nothing looked at their change.
		return ConclusionFailure, "gate could not run",
			"```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```"
	case err != nil:
		return ConclusionFailure, "gate failed", "```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```"
	case skipped:
		// A skipped gate concludes `success`, not `skipped`: the commit *is*
		// gated — by the note Warden signed — and a branch protection rule
		// waiting on this check must be satisfied. The summary says how.
		return ConclusionSuccess, "gate satisfied by warden provenance", reason
	default:
		return ConclusionSuccess, "gate passed", reason
	}
}

// PublishSummary renders the body of the publish check. Like the prove
// check's, its error is what kiln concluded, never a command's output (#307).
//
// It lists every artifact the run produced, because a release that shipped an
// image and a set of binaries is one event, and splitting it across two checks
// would make branch protection wait on a name that does not always exist.
func PublishSummary(artifacts []run.Artifact, err error) (Conclusion, string, string) {
	if err != nil {
		return ConclusionFailure, "publish failed", "```\n" + strings.TrimSpace(run.WithoutOutput(err)) + "\n```"
	}
	if len(artifacts) == 0 {
		return ConclusionNeutral, "nothing published", "No artifact was routed to this event."
	}

	var b strings.Builder
	allSigned := true
	for _, a := range artifacts {
		if !a.Signed {
			allSigned = false
		}
		switch a.Kind {
		case "binaries":
			fmt.Fprintf(&b, "**release `%s`** — checksums `%s`\n\n", a.Reference, a.Digest)
		default:
			fmt.Fprintf(&b, "**image** `%s`\n\n", a.Reference)
		}
		for _, name := range a.Names {
			fmt.Fprintf(&b, "- `%s`\n", name)
		}
		b.WriteString("\n")
	}

	if !allSigned {
		// A rehearsal must never read as a real artifact on a pull request page.
		b.WriteString("Dry run: nothing was pushed or signed.\n")
		return ConclusionNeutral, "dry run", b.String()
	}
	b.WriteString("Signed with cosign. RollOps can pin the image digest.\n")
	return ConclusionSuccess, summaryTitle(artifacts), b.String()
}

// summaryTitle names what was produced, so the check line is readable without
// opening it.
func summaryTitle(artifacts []run.Artifact) string {
	kinds := make([]string, 0, 2)
	for _, a := range artifacts {
		label := "image"
		if a.Kind == "binaries" {
			label = "binaries"
		}
		if !slices.Contains(kinds, label) {
			kinds = append(kinds, label)
		}
	}
	return "published and signed: " + strings.Join(kinds, " + ")
}

// killedRecovery is what a killed warden's check says happens next (#332).
const killedRecovery = "warden was ended by a signal kiln did not send (the out-of-memory killer, macOS jetsam, " +
	"an operator's kill, or a step of the gate killing its parent), so nothing judged the change. kiln retries it " +
	"as a box failure, with backoff; after 6 in a row it falls back to the daily retry. A gate that is killed " +
	"every time is most often one that runs the machine out of memory."
