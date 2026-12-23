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
	"time"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/boot"
	"go.klarlabs.de/kiln/internal/infrastructure/envconfig"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
	"go.klarlabs.de/kiln/internal/infrastructure/github"
	"go.klarlabs.de/kiln/internal/infrastructure/refusal"
)

// boxInfo is what kiln says about an installed box. Deliberately little: a
// box's unit also carries its environment (cosign key references, the App's
// key file path), and none of that is read, let alone repeated.
type boxInfo struct {
	// Name is the unit's label without de.klarlabs.kiln.
	Name string `json:"name"`
	// Dir is the box clone the schedule runs in.
	Dir string `json:"dir"`
	// Repository is owner/name as the box's unit names it (KILN_REMOTE_URL,
	// KILN_REMOTE_URLS or GITHUB_REPOSITORY), never the URL, which can carry
	// a credential, and never the clone's origin, which the box's untrusted
	// runs can rewrite (#236). Empty for a unit that names none.
	Repository string `json:"repository,omitempty"`
	// Ledger is the run ledger the box writes.
	Ledger string `json:"ledger"`
	// Unit is the schedule file the box was found by.
	Unit string `json:"unit"`
	// User is who the box runs as: empty for you (a LaunchAgent or a
	// systemd user unit), or the user its system unit names (ADR 0015).
	User string `json:"user,omitempty"`
	// Refusing is the box's refusal to build, while it lasts (#351): which
	// guard, since when. Nil for a box that runs, or whose record this
	// user cannot read (a box with a user of its own).
	Refusing *boxRefusal `json:"refusing,omitempty"`
}

// boxRefusal is what box list says of a refusal: no commits it told, and
// no words from the record: the reason is the fixed text for its kind.
type boxRefusal struct {
	Kind   string    `json:"kind"`
	Reason string    `json:"reason"`
	Since  time.Time `json:"since"`
}

// refusingOf reads the refusal of the box at dir, from the record beside
// the tool guard's: under the KILN_TOOLGUARD_DIR the box's unit sets, else
// this process's (the user's cache by default). An unreadable record, or
// one of a kind kiln does not know, reads as none: box list shows what it
// can see, and never a record's own words.
func refusingOf(unit, dir string) *boxRefusal {
	state := envconfig.Load().ToolGuardDir
	if env, err := unitEnvironment(unit); err == nil && env["KILN_TOOLGUARD_DIR"] != "" {
		state = env["KILN_TOOLGUARD_DIR"]
	}
	path, err := refusal.PathFor(state, dir)
	if err != nil {
		return nil
	}
	rec, ok, err := refusal.Read(path)
	if err != nil || !ok {
		return nil
	}
	r, known := ports.RefusalOfKind(rec.Kind)
	if !known {
		return nil
	}
	return &boxRefusal{Kind: r.Kind, Reason: r.Reason, Since: rec.Since}
}

const boxLabelPrefix = "de.klarlabs.kiln."

var plistWorkdir = regexp.MustCompile(`<key>WorkingDirectory</key>\s*<string>([^<]*)</string>`)

// discoverBoxes lists the boxes `kiln box install` installed for this user,
// on macOS (launchd) and Linux (systemd), from their unit files. Of each
// unit it reads the working directory and nothing else.
func discoverBoxes() ([]boxInfo, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find the home directory: %w", err)
	}
	var boxes []boxInfo
	add := func(unit, runAs string) {
		dir, err := unitWorkdir(unit)
		if err != nil || dir == "" {
			return
		}
		ledger := filepath.Join(dir, envconfig.DefaultDB)
		boxes = append(boxes, boxInfo{
			Name: boxUnitName(unit), Dir: dir, Unit: unit, User: runAs,
			Repository: unitRepository(unit, dir),
			Ledger:     ledger,
			Refusing:   refusingOf(unit, dir),
		})
	}
	for _, unit := range operatorUnits(home) {
		add(unit, "")
	}
	// Boxes that run as their own user (ADR 0015). Their units are
	// world-readable, and kiln reads only the directory and the user.
	for _, unit := range systemUnits(boxSystemUnitDirs) {
		runAs, err := unitUser(unit)
		switch {
		case err != nil:
			runAs = "unknown (unit unreadable)"
		case runAs == "":
			runAs = "root"
		}
		add(unit, runAs)
	}
	slices.SortFunc(boxes, func(a, b boxInfo) int { return strings.Compare(a.Name, b.Name) })
	return boxes, nil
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

// repositoryOf is owner/name of a clone's origin, or empty. Only for the
// caller's own checkout, which --box auto matches against the boxes' units.
func repositoryOf(ctx context.Context, dir string) string {
	repo, err := github.DiscoverRepo(ctx, execx.NewSystem(), dir, "", "")
	if err != nil {
		return ""
	}
	return repo.Owner + "/" + repo.Name
}

// unitRepository is owner/name of the repository a box's unit names, or
// empty: the box's runs can rewrite its clone, not its unit.
func unitRepository(unit, dir string) string {
	env, err := unitEnvironment(unit)
	if err != nil {
		return ""
	}
	repo, err := boot.OperatorRepository(dir, envconfig.Env{
		RemoteURL:  env["KILN_REMOTE_URL"],
		RemoteURLs: envconfig.ParseRemoteURLs(env["KILN_REMOTE_URLS"]),
		Repository: env["GITHUB_REPOSITORY"],
	})
	if err != nil {
		return ""
	}
	return repo.String()
}

// selectBox resolves --box: a box's name, or auto for the one box that
// watches the same repository as dir. An agent works in a worktree of its
// own while the box records runs in its clone; this is how it finds them.
func selectBox(ctx context.Context, sel, dir string) (boxInfo, error) {
	boxes, err := discoverBoxes()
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
func listBoxes(io IO, asJSON bool) error {
	boxes, err := discoverBoxes()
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
	shared := sharedRefusal(boxes)
	for _, b := range boxes {
		runAs := b.User
		if runAs == "" {
			runAs = "(you)"
		}
		io.printf("%-20s %-28s %-10s %s\n", b.Name, b.Repository, runAs, b.Dir)
		if r := b.Refusing; r != nil && shared == nil {
			io.printf("  refuses to build since %s: %s\n    clear: %s\n", refusalTime(r.Since), r.Reason, clearCommand(r.Kind, "--box "+b.Name))
		}
	}
	if shared != nil {
		io.printf("\nevery box refuses to build since %s: %s\n  clear them all: %s\n",
			refusalTime(shared.Since), shared.Reason, clearCommand(shared.Kind, "--all"))
	}
	return nil
}

// sharedRefusal is the refusal every box shares, of the same guard, with
// the earliest start; nil unless there are two boxes or more and all of
// them refuse alike. One cause on a machine is said once (#351).
func sharedRefusal(boxes []boxInfo) *boxRefusal {
	if len(boxes) < 2 {
		return nil
	}
	var shared *boxRefusal
	for _, b := range boxes {
		r := b.Refusing
		if r == nil || (shared != nil && r.Kind != shared.Kind) {
			return nil
		}
		if shared == nil || r.Since.Before(shared.Since) {
			copied := *r
			shared = &copied
		}
	}
	return shared
}

// clearCommand is what ends a refusal of kind: for the tools, the one
// command, scoped by which (--box NAME, --dir DIR or --all); for the other
// guards, what the operator reviews.
func clearCommand(kind, which string) string {
	if kind == ports.RefusalTools.Kind {
		return "review the change, then `kiln box ack-tools " + which + "`"
	}
	for _, r := range []ports.Refusal{ports.RefusalGit, ports.RefusalContainers} {
		if r.Kind == kind {
			return r.Clear
		}
	}
	return "see `kiln box log`"
}

// refusalTime is a refusal's start, to the minute, in UTC.
func refusalTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }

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
