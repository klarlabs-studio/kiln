package watch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// DiscoveredFile records when the box first found each commit of each ref
// eligible to build, so a run measures its time to a result from there,
// across deferrals and earlier attempts (#192). It is a measurement only:
// nothing is decided from it, and a file that cannot be read starts over.
const DiscoveredFile = ".kiln/discovered.json"

// discoveryHorizon is how long an entry is kept: longer than any commit stays
// eligible without building, short enough that the file stays small.
const discoveryHorizon = 14 * 24 * time.Hour

// discoveries maps a job's ref and commit to when it was first eligible.
type discoveries map[string]time.Time

func discoveryKey(j Job) string { return j.Ref + " " + j.SHA }

func loadDiscoveries(dir string) discoveries {
	d := discoveries{}
	raw, err := os.ReadFile(filepath.Join(dir, DiscoveredFile)) //nolint:gosec // the box's own state file
	if err == nil {
		_ = json.Unmarshal(raw, &d)
	}
	return d
}

// first is when j was first eligible, recording now when it never was.
func (d discoveries) first(j Job, now time.Time) time.Time {
	k := discoveryKey(j)
	if t, ok := d[k]; ok && !t.After(now) {
		return t
	}
	d[k] = now
	return now
}

// save writes the entries younger than the horizon.
func (d discoveries) save(dir string, now time.Time) error {
	for k, t := range d {
		if now.Sub(t) > discoveryHorizon {
			delete(d, k)
		}
	}
	path := filepath.Join(dir, DiscoveredFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
