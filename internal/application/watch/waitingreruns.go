package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// WaitingRerunsFile lists the red pull request heads a box holds until no
// other build waits for the machine (#412). kiln status reads it, so a held
// rerun is seen, never silently dropped. Nothing is decided from it.
const WaitingRerunsFile = ".kiln/waiting-reruns.json"

// maxHeldList is the held list's limit, on reading and writing: it holds a
// few pull request refs, so a foreign file never becomes millions of
// entries.
const maxHeldList = 64 << 10

// errNotHeldList is a held list that is not a regular file of at most
// maxHeldList bytes.
var errNotHeldList = errors.New("not a plain held list")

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
		// The list is kiln status's for pull requests; a held push or tag
		// is said in the log and the tick's summary.
		if wait.Idle && strings.HasPrefix(wait.Job.Ref, "refs/pull/") {
			found.Reruns = append(found.Reruns, WaitingRerun{Ref: wait.Job.Ref, SHA: wait.Job.SHA})
		}
	}
	raw, err := json.Marshal(found)
	switch {
	case err != nil:
	case len(raw) > maxHeldList:
		err = fmt.Errorf("%d bytes: %w", len(raw), errNotHeldList)
	default:
		err = writeStateFile(filepath.Join(w.Dir, WaitingRerunsFile), raw)
	}
	if err != nil {
		w.logger().Debug("could not record the held reruns", "err", err)
	}
}

// forgetWaitingReruns removes the list, as a box with the setting off holds
// nothing. A list already gone is not an error.
func (w *Watcher) forgetWaitingReruns() {
	err := os.Remove(filepath.Join(w.Dir, WaitingRerunsFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		w.logger().Debug("could not remove the held reruns' list", "err", err)
	}
}

// ReadWaitingReruns reads what the last tick held. Only a pull request ref
// and a full commit id are read back: the file is trusted for nothing else,
// and kiln status prints nothing else.
func ReadWaitingReruns(dir string) (WaitingReruns, bool) {
	raw, err := readHeldList(filepath.Join(dir, WaitingRerunsFile))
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

// readHeldList reads the held list as a plain file: no link followed, no
// waiting on a pipe, a regular file of at most maxHeldList bytes.
func readHeldList(path string) ([]byte, error) {
	f, err := openPlain(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxHeldList {
		return nil, errNotHeldList
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxHeldList+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxHeldList {
		return nil, errNotHeldList
	}
	return raw, nil
}
