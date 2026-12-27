package watch

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/application/engine"
	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/domain/run"
)

// WaitingTagsFile lists the tags a box with watch.tags off would otherwise
// build (#373): its releases are built by hand, and a pushed tag waits for
// someone. kiln status reads it. Nothing is decided from it.
const WaitingTagsFile = ".kiln/waiting-tags.json"

// WaitingTag is one tag that waits: its ref and the commit it names.
type WaitingTag struct {
	Name string `json:"name"`
	SHA  string `json:"sha"`
}

// WaitingTags is what the last tick found.
type WaitingTags struct {
	Checked time.Time    `json:"checked"`
	Tags    []WaitingTag `json:"tags"`
}

// Command is how an operator builds the tag by hand.
func (t WaitingTag) Command() string {
	return "kiln run --event tag --ref " + t.Name + " --sha " + t.SHA
}

// tellsOfTags reports whether this box keeps tags off for a pipeline that
// does something on a tag: the one case where a tag can wait unseen.
func (w *Watcher) tellsOfTags() bool {
	return !w.BranchesOnly && !w.Pipeline.WatchTags() && len(w.Pipeline.On.Tag) > 0
}

// sayWaitingTags says which tags the box would build if tags were on, by
// the rules a box with tags on applies (superseded tags and the ledger), in
// the box log with the command that builds each, and in WaitingTagsFile.
// It never builds or fetches anything.
func (w *Watcher) sayWaitingTags(remote ports.RemoteRefs, dryRun bool) {
	path := filepath.Join(w.Dir, WaitingTagsFile)
	if !w.tellsOfTags() {
		if !dryRun {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				w.logger().Debug("could not remove the waiting tags file", "err", err)
			}
		}
		return
	}
	tags := w.tagJobs(remote)
	tags = w.dropSuperseded(tags, tags, nil)
	found := WaitingTags{Checked: w.now(), Tags: []WaitingTag{}}
	for _, j := range tags {
		switch verdict, _ := engine.Decide(w.Store, j.SHA, j.Ref, w.now(), w.Engine.Inputs(w.Pipeline)); verdict {
		case engine.Build, engine.Republish:
			t := WaitingTag{Name: j.Ref, SHA: j.SHA}
			found.Tags = append(found.Tags, t)
			w.logger().Info(strings.TrimPrefix(j.Ref, "refs/tags/")+" is not built: this box does not build tags (watch.tags: false)",
				"sha", run.ShortSHA(j.SHA), "build_with", t.Command())
		}
	}
	if dryRun {
		return
	}
	raw, err := json.Marshal(found)
	if err == nil {
		err = writeStateFile(path, raw)
	}
	if err != nil {
		w.logger().Debug("could not record the waiting tags", "err", err)
	}
}

// ReadWaitingTags reads what the box's last tick found, for kiln status.
// A missing or unreadable file is no waiting tags.
func ReadWaitingTags(dir string) (WaitingTags, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, WaitingTagsFile)) //nolint:gosec // the box's own state file
	if err != nil {
		return WaitingTags{}, false
	}
	var w WaitingTags
	if json.Unmarshal(raw, &w) != nil {
		return WaitingTags{}, false
	}
	// The file is the box's state, but on macOS a run without secrets runs
	// as the same user and can write it: only a tag ref and a full commit id
	// are read back, so kiln status never prints control characters or a
	// command for anything but a tag.
	kept := w.Tags[:0]
	for _, t := range w.Tags {
		if wellFormed(t) {
			kept = append(kept, t)
		}
	}
	w.Tags = kept
	return w, true
}

var (
	tagRefPattern   = regexp.MustCompile(`^refs/tags/[A-Za-z0-9][A-Za-z0-9._+/-]{0,199}$`)
	commitIDPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
)

// wellFormed reports whether t names a tag ref and a full commit id.
func wellFormed(t WaitingTag) bool {
	return tagRefPattern.MatchString(t.Name) && !strings.Contains(t.Name, "..") &&
		commitIDPattern.MatchString(t.SHA)
}
