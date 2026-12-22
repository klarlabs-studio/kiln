// Package retryreq reads and writes the operator's retry requests (kiln
// retry, ADR 0018): one repository, one full commit id, used once, in a
// directory only the operator can write. The box reads the directory and
// never creates, changes or widens it; anything it cannot trust is skipped
// and never acted on.
package retryreq

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"go.klarlabs.de/kiln/internal/domain/run"
)

const (
	// MaxAge is how long a request stands: older ones are ignored, and
	// consumed ids are forgotten after it.
	MaxAge = 7 * 24 * time.Hour
	// MaxSize bounds a request file.
	MaxSize = 4 << 10
	// MaxReason bounds a request's reason, in characters.
	MaxReason = 200
	// skew allows a request dated a little ahead of the box's clock.
	skew = 5 * time.Minute
)

var (
	idPattern     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
)

// Dir is one box's retry directory and the state its consumed ids go to.
type Dir struct {
	// Path is the retry directory; UID is the operator's, which must own it
	// and every request in it.
	Path string
	UID  int
	// Consumed is the box's own record of the request ids it acted on.
	Consumed string
	// Log, when set, hears about every file skipped and why.
	Log func(msg string, args ...any)
}

// request is a request file's exact contents.
type request struct {
	ID          string `json:"id"`
	Repository  string `json:"repository"`
	Commit      string `json:"commit"`
	Reason      string `json:"reason,omitempty"`
	RequestedAt string `json:"requested_at"`
}

// Write makes one request, for kiln retry run by the operator: created
// exclusively, readable by the box when perm says so. It returns the id.
func (d *Dir) Write(repository, commit, reason string, at time.Time) (string, error) {
	return d.WriteMode(repository, commit, reason, at, 0o600)
}

// WriteMode is Write with the file's mode: 0644 for a box on its own user,
// which must read it.
func (d *Dir) WriteMode(repository, commit, reason string, at time.Time, perm os.FileMode) (string, error) {
	if repository == "" {
		return "", errors.New("retry: no repository")
	}
	if Reason(reason) != reason {
		return "", fmt.Errorf("retry: the reason must be one line of at most %d characters, with no control characters", MaxReason)
	}
	if !commitPattern.MatchString(commit) {
		return "", fmt.Errorf("retry: %q is not a full commit id (40 or 64 lower-case hex digits)", commit)
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("retry: %w", err)
	}
	id := hex.EncodeToString(b[:])
	raw, err := json.Marshal(request{ID: id, Repository: repository, Commit: commit, Reason: reason,
		RequestedAt: at.UTC().Format(time.RFC3339Nano)})
	if err != nil {
		return "", fmt.Errorf("retry: %w", err)
	}
	if len(raw) > MaxSize {
		return "", fmt.Errorf("retry: the request is over %d bytes: shorten the reason", MaxSize)
	}
	f, err := os.OpenFile(filepath.Join(d.Path, id+".json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return "", fmt.Errorf("retry: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("retry: %w", err)
	}
	if err := f.Chmod(perm); err != nil { // past the umask
		_ = f.Close()
		return "", fmt.Errorf("retry: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("retry: %w", err)
	}
	return id, nil
}

// Check says whether the box would trust the directory: kiln retry asks
// before it writes, rather than leave a request nobody reads.
func (d *Dir) Check() error {
	if err := trustedDir(d.Path, d.UID); err != nil {
		return fmt.Errorf("retry: %s: %w", d.Path, err)
	}
	return nil
}

// Pending are the requests for repository the box may act on now, oldest
// first. A directory that does not exist holds none. A directory it cannot
// trust is an error, and nothing in it is read.
func (d *Dir) Pending(repository string, now time.Time) ([]run.RetryRequest, error) {
	if _, err := os.Lstat(d.Path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err := trustedDir(d.Path, d.UID); err != nil {
		return nil, fmt.Errorf("retry: not reading %s: %w", d.Path, err)
	}
	consumed, err := d.consumed()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(d.Path)
	if err != nil {
		return nil, fmt.Errorf("retry: %w", err)
	}
	var out []run.RetryRequest
	for _, e := range entries {
		r, why := d.read(e.Name())
		switch {
		case why != "":
			d.log("retry request skipped", "file", e.Name(), "why", why)
		case r.Repository != repository, consumed[r.ID] != "":
		case r.RequestedAt.Before(now.Add(-MaxAge)):
			d.log("retry request skipped", "file", e.Name(), "why", "older than "+MaxAge.String())
		case r.RequestedAt.After(now.Add(skew)):
			d.log("retry request skipped", "file", e.Name(), "why", "dated in the future")
		default:
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestedAt.Before(out[j].RequestedAt) })
	return out, nil
}

// read opens one entry as a request; why says why it cannot be one.
func (d *Dir) read(name string) (run.RetryRequest, string) {
	id, ok := cutSuffix(name, ".json")
	if !ok || !idPattern.MatchString(id) {
		return run.RetryRequest{}, "not named <id>.json"
	}
	raw, uid, err := openTrusted(filepath.Join(d.Path, name), d.UID)
	if err != nil {
		return run.RetryRequest{}, err.Error()
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var req request
	if err := dec.Decode(&req); err != nil {
		return run.RetryRequest{}, "not a request: " + err.Error()
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return run.RetryRequest{}, "not a request: trailing data"
	}
	at, err := time.Parse(time.RFC3339Nano, req.RequestedAt)
	switch {
	case req.ID != id:
		return run.RetryRequest{}, "its id is not its name"
	case req.Repository == "":
		return run.RetryRequest{}, "no repository"
	case !commitPattern.MatchString(req.Commit):
		return run.RetryRequest{}, "not a full commit id"
	case err != nil:
		return run.RetryRequest{}, "no time"
	}
	return run.RetryRequest{ID: req.ID, Repository: req.Repository, Commit: req.Commit, Reason: Reason(req.Reason),
		RequestedAt: at, UID: uid}, ""
}

// Consume records that a run started for request id, so it is never acted
// on again; ids older than MaxAge are forgotten.
func (d *Dir) Consume(id string, now time.Time) error {
	consumed, err := d.consumed()
	if err != nil {
		return err
	}
	consumed[id] = now.UTC().Format(time.RFC3339)
	for k, v := range consumed {
		if at, err := time.Parse(time.RFC3339, v); err == nil && at.Before(now.Add(-MaxAge)) {
			delete(consumed, k)
		}
	}
	raw, err := json.Marshal(consumed)
	if err != nil {
		return fmt.Errorf("retry: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(d.Consumed), 0o700); err != nil {
		return fmt.Errorf("retry: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(d.Consumed), ".consumed-*")
	if err != nil {
		return fmt.Errorf("retry: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("retry: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("retry: %w", err)
	}
	if err := os.Rename(tmp.Name(), d.Consumed); err != nil {
		return fmt.Errorf("retry: %w", err)
	}
	return nil
}

func (d *Dir) consumed() (map[string]string, error) {
	raw, err := os.ReadFile(d.Consumed)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("retry: %w", err)
	}
	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		// A record that does not parse is started afresh: the worst it
		// costs is one more run of a request within its MaxAge, and a
		// re-run is all a request can ever cause (ADR 0018).
		d.log("retry: the consumed-request record does not parse; starting it afresh", "err", err)
		return map[string]string{}, nil
	}
	return out, nil
}

func (d *Dir) log(msg string, args ...any) {
	if d.Log != nil {
		d.Log(msg, args...)
	}
}

func cutSuffix(s, suffix string) (string, bool) {
	if len(s) < len(suffix) || s[len(s)-len(suffix):] != suffix {
		return s, false
	}
	return s[:len(s)-len(suffix)], true
}

// Reason is a request's reason as kiln keeps and shows it: one line, every
// control or format character (a terminal escape, a newline, a bidi
// override) replaced, at most MaxReason characters. A gate may have written
// the file on a box that runs as the operator (#322 review).
func Reason(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == MaxReason {
			break
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			r = '\uFFFD'
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
