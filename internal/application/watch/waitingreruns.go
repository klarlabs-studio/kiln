package watch

import (
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/statefile"
)

// WaitingRerunsFile lists the red pull request heads a box holds until no
// other build waits for the machine (#412). kiln status reads it, so a held
// rerun is seen, never silently dropped. Nothing is decided from it.
const WaitingRerunsFile = ".kiln/waiting-reruns.json"

// WaitingRerun is one held rerun: the pull request ref and its head.
type WaitingRerun struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

// WaitingReruns is what the last tick held.
type WaitingReruns struct {
	Checked time.Time      `json:"checked"`
	Reruns  []WaitingRerun `json:"reruns"`
}

// sayWaitingReruns records the reruns res holds, an empty list included,
// so the file always says what the last tick did.
func (w *Watcher) sayWaitingReruns(res Result) {
	found := WaitingReruns{Checked: w.now(), Reruns: []WaitingRerun{}}
	for _, wait := range res.Waiting {
		if wait.Idle {
			found.Reruns = append(found.Reruns, WaitingRerun{Ref: wait.Job.Ref, SHA: wait.Job.SHA})
		}
	}
	raw, err := json.Marshal(found)
	if err == nil {
		err = writeStateFile(filepath.Join(w.Dir, WaitingRerunsFile), raw)
	}
	if err != nil {
		w.logger().Debug("could not record the held reruns", "err", err)
	}
}

// forgetWaitingReruns removes the list, as a box with the setting off holds
// nothing. A list already gone is not an error. From .kiln down no link
// is followed: a linked .kiln removes nothing elsewhere.
func (w *Watcher) forgetWaitingReruns() {
	err := statefile.Remove(filepath.Join(w.Dir, WaitingRerunsFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logger().Debug("could not remove the held reruns' list", "err", err)
	}
}

// ReadWaitingReruns reads what the last tick held. Only a pull request ref
// and a full commit id are read back: a run without secrets can write the
// box's state on macOS, and kiln status must print nothing else.
func ReadWaitingReruns(dir string) (WaitingReruns, bool) {
	raw, err := readStateFile(filepath.Join(dir, WaitingRerunsFile))
	if err != nil {
		return WaitingReruns{}, false
	}
	var w WaitingReruns
	if json.Unmarshal(raw, &w) != nil {
		return WaitingReruns{}, false
	}
	kept := w.Reruns[:0]
	for _, r := range w.Reruns {
		if pullRefPattern.MatchString(r.Ref) && commitIDPattern.MatchString(r.SHA) {
			kept = append(kept, r)
		}
	}
	w.Reruns = kept
	return w, true
}

var pullRefPattern = regexp.MustCompile(`^refs/pull/[0-9]{1,9}/head$`)
