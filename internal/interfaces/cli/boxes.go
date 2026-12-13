package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
)

// boxInfo is what kiln says about an installed box. Deliberately little: a
// box's unit also carries its environment (cosign key references, the App's
// key file path), and none of that is read, let alone repeated.
type boxInfo struct {
	// Name is the unit's label without de.klarlabs.kiln.
	Name string `json:"name"`
	// Dir is the box clone the schedule runs in.
	Dir string `json:"dir"`
	// Repository is owner/name from the clone's origin, never the URL,
	// which can carry a credential.
	Repository string `json:"repository,omitempty"`
	// Ledger is the run ledger the box writes.
	Ledger string `json:"ledger"`
	// Unit is the schedule file the box was found by.
	Unit string `json:"unit"`
}

const boxLabelPrefix = "de.klarlabs.kiln."

var plistWorkdir = regexp.MustCompile(`<key>WorkingDirectory</key>\s*<string>([^<]*)</string>`)

// discoverBoxes lists the boxes `kiln box install` installed for this user,
// on macOS (launchd) and Linux (systemd), from their unit files. Of each
// unit it reads the working directory and nothing else.
func discoverBoxes(ctx context.Context) ([]boxInfo, error) {
	boxes, err := boxUnits()
	if err != nil {
		return nil, err
	}
	for i := range boxes {
		boxes[i].Repository = repositoryOf(ctx, boxes[i].Dir)
	}
	return boxes, nil
}

// boxUnits are the installed boxes as their unit files name them, without
// starting anything: no git, so it can run before the tool guard has looked.
func boxUnits() ([]boxInfo, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find the home directory: %w", err)
	}
	var boxes []boxInfo
	for _, pattern := range []string{
		filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"*.plist"),
		filepath.Join(home, ".config", "systemd", "user", boxLabelPrefix+"*.service"),
	} {
		units, err := filepath.Glob(pattern)
		if err != nil {
			return nil, err
		}
		for _, unit := range units {
			dir, err := unitWorkdir(unit)
			if err != nil || dir == "" {
				continue
			}
			name := strings.TrimPrefix(strings.TrimSuffix(filepath.Base(unit), filepath.Ext(unit)), boxLabelPrefix)
			boxes = append(boxes, boxInfo{
				Name: name, Dir: dir, Unit: unit,
				Ledger: filepath.Join(dir, envconfig.DefaultDB),
			})
		}
	}
	slices.SortFunc(boxes, func(a, b boxInfo) int { return strings.Compare(a.Name, b.Name) })
	return boxes, nil
}

// inBox reports that dir is an installed box's clone, the same directory
// however it is spelled. It is boot.Options.InBox for `kiln run`: a run
// outside every box keeps its tool guard record to its own directory
// (#173). An error leaves the record host-wide.
func inBox(_ context.Context, dir string) (bool, error) {
	boxes, err := boxUnits()
	if err != nil {
		return false, err
	}
	want := canonicalDir(dir)
	for _, b := range boxes {
		if canonicalDir(b.Dir) == want {
			return true, nil
		}
	}
	return false, nil
}

func canonicalDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return filepath.Clean(dir)
}

// unitWorkdir reads WorkingDirectory from a launchd plist or a systemd unit.
func unitWorkdir(unit string) (string, error) {
	raw, err := os.ReadFile(unit) //nolint:gosec // a unit file kiln installed, found by its label
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(unit, ".plist") {
		if m := plistWorkdir.FindSubmatch(raw); m != nil {
			return html.UnescapeString(strings.TrimSpace(string(m[1]))), nil
		}
		return "", nil
	}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "WorkingDirectory="); ok {
			return strings.TrimSpace(v), nil
		}
	}
	return "", sc.Err()
}

// repositoryOf is owner/name of a clone's origin, or empty.
func repositoryOf(ctx context.Context, dir string) string {
	repo, err := github.DiscoverRepo(ctx, execx.NewSystem(), dir, "", "")
	if err != nil {
		return ""
	}
	return repo.Owner + "/" + repo.Name
}

// selectBox resolves --box: a box's name, or auto for the one box that
// watches the same repository as dir. An agent works in a worktree of its
// own while the box records runs in its clone; this is how it finds them.
func selectBox(ctx context.Context, sel, dir string) (boxInfo, error) {
	boxes, err := discoverBoxes(ctx)
	if err != nil {
		return boxInfo{}, wrapExit(ExitConfig, err)
	}
	names := make([]string, 0, len(boxes))
	for _, b := range boxes {
		names = append(names, b.Name)
	}
	known := strings.Join(names, ", ")
	if known == "" {
		known = "none"
	}

	if sel != "auto" {
		for _, b := range boxes {
			if b.Name == sel {
				return b, nil
			}
		}
		return boxInfo{}, failWith(ExitConfig, "no box %q is installed (installed: %s)", sel, known)
	}

	want := repositoryOf(ctx, dir)
	if want == "" {
		return boxInfo{}, failWith(ExitConfig,
			"--box auto: %s has no GitHub origin to match a box by; name the box (installed: %s)", dir, known)
	}
	var match []boxInfo
	for _, b := range boxes {
		if strings.EqualFold(b.Repository, want) {
			match = append(match, b)
		}
	}
	switch len(match) {
	case 1:
		return match[0], nil
	case 0:
		return boxInfo{}, failWith(ExitConfig, "no installed box watches %s (installed: %s)", want, known)
	default:
		var several []string
		for _, b := range match {
			several = append(several, b.Name)
		}
		return boxInfo{}, failWith(ExitConfig, "several boxes watch %s (%s); name one with --box",
			want, strings.Join(several, ", "))
	}
}

// listBoxes is `kiln box list`.
func listBoxes(ctx context.Context, io IO, asJSON bool) error {
	boxes, err := discoverBoxes(ctx)
	if err != nil {
		return wrapExit(ExitConfig, err)
	}
	if asJSON {
		if boxes == nil {
			boxes = []boxInfo{}
		}
		return writeJSON(io, boxes)
	}
	if len(boxes) == 0 {
		io.print("no boxes installed\n")
		return nil
	}
	for _, b := range boxes {
		io.printf("%-20s %-28s %s\n", b.Name, b.Repository, b.Dir)
	}
	return nil
}

// maxBoxLogLines bounds `kiln box log`: the log is rotated, but a tail is
// what anyone reading it wants.
const maxBoxLogLines = 2000

// tailBoxLog is `kiln box log`: the last lines of the box's tick log.
func tailBoxLog(io IO, repo string, lines int) error {
	if lines <= 0 || lines > maxBoxLogLines {
		return failWith(ExitUsage, "--lines must be between 1 and %d", maxBoxLogLines)
	}
	raw, err := os.ReadFile(boxLogPath(repo))
	if errors.Is(err, os.ErrNotExist) {
		return failWith(ExitError, "no box log at %s: the first tick has not run", boxLogPath(repo))
	}
	if err != nil {
		return wrapExit(ExitError, err)
	}
	all := strings.SplitAfter(string(raw), "\n")
	if all[len(all)-1] == "" {
		all = all[:len(all)-1]
	}
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	io.print(strings.Join(all, ""))
	return nil
}
