package cli

import "go.klarlabs.de/kiln/internal/domain/run"

// printReattested says what a box under KILN_REATTESTED made of the
// remote's re-attested note: that it stood in for the gate (accept), or
// what it would have done beside the run's full gate (compare).
func printReattested(io IO, r *run.Run) {
	rec := r.Reattested
	if rec == nil {
		return
	}
	// Stood in only when that note is the run's proof; a run skipped
	// otherwise was skipped by another proof.
	decided := "the gate decided"
	if r.Skipped {
		decided = "another proof stood in for the gate"
	}
	switch {
	case rec.Accepted && r.Skipped && r.ProofNote == rec.Note:
		io.printf("reattest the remote's re-attested note %s stood in for the gate (%s)\n", run.ShortSHA(rec.Note), rec.Reason)
	case rec.Accepted:
		io.printf("reattest the remote's re-attested note %s would have stood in (%s); %s\n",
			run.ShortSHA(rec.Note), rec.Reason, decided)
	default:
		io.printf("reattest the remote's re-attested note %s would not have stood in: %s; %s\n",
			run.ShortSHA(rec.Note), rec.Reason, decided)
	}
}
