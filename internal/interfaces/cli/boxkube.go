package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// A box ticks as the operator, and a kube client with no KUBECONFIG reads
// ~/.kube/config and uses its current context — on an operator's machine,
// often production (#181). The unit therefore pins one: the null device by
// default, or the single file named with `kiln box install --kubeconfig`.
// execx.HardenKube enforces the same for every subprocess kiln starts; the
// unit pins it for anything the schedule runs outside that seam, and so that
// a kiln older than the fix cannot fall back either.

// pinKubeconfig is the default every unit gets: a kubeconfig naming no
// cluster.
func (a *agent) pinKubeconfig() {
	a.env["KUBECONFIG"] = os.DevNull
	delete(a.env, execx.KubeconfigOptIn)
}

// useKubeconfig records the operator's explicit opt-in: one existing file
// outside ~/.kube, and not a copy of ~/.kube/config. A refused path leaves
// the empty pin in place.
func (a *agent) useKubeconfig(path string) error {
	if path == "" {
		return nil
	}
	if strings.ContainsRune(path, os.PathListSeparator) {
		return fmt.Errorf("--kubeconfig takes one file, not a list: %s", path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("--kubeconfig: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("--kubeconfig %s is not a file", abs)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if why := operatorKubeconfig(abs, home); why != "" {
		return fmt.Errorf("--kubeconfig %s %s: a box gets a dedicated, least-privilege kubeconfig "+
			"for the one cluster it needs, kept outside ~/.kube, never one of yours", abs, why)
	}
	a.env["KUBECONFIG"] = abs
	a.env[execx.KubeconfigOptIn] = abs
	return nil
}

// kubeDir is the operator's kube directory; defaultKubeconfig is where kube
// clients look when KUBECONFIG is unset.
func kubeDir(home string) string           { return filepath.Join(home, ".kube") }
func defaultKubeconfig(home string) string { return filepath.Join(kubeDir(home), "config") }

// operatorKubeconfig says how path is one of the operator's own
// kubeconfigs, or "" when it is not. Everything under ~/.kube counts —
// ~/.kube/prod-admin.yaml is no better than ~/.kube/config — by name or
// through a symlink; so does the default file under another name (a hard
// link, or a copy with the same contents).
func operatorKubeconfig(path, home string) string {
	if under(filepath.Clean(path), kubeDir(home)) {
		return "is in ~/.kube"
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		dir := kubeDir(home)
		if d, err := filepath.EvalSymlinks(dir); err == nil {
			dir = d
		}
		if under(real, dir) {
			return "resolves into ~/.kube"
		}
	}
	def := defaultKubeconfig(home)
	a, errA := os.Stat(path)
	b, errB := os.Stat(def)
	if errA != nil || errB != nil {
		return ""
	}
	if os.SameFile(a, b) {
		return "is ~/.kube/config under another name"
	}
	if a.Size() == b.Size() {
		mine, err1 := os.ReadFile(path)  //nolint:gosec // the operator named this file
		theirs, err2 := os.ReadFile(def) //nolint:gosec // compared, never printed
		if err1 == nil && err2 == nil && bytes.Equal(mine, theirs) {
			return "is a copy of ~/.kube/config"
		}
	}
	return ""
}

// under reports whether path is dir or inside it.
func under(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// kubeReach says what is wrong with a unit's kube environment, or "" when
// nothing is: no pin at all, one that leads to the operator's kubeconfigs,
// or a KUBECONFIG added by hand that kiln no longer hands its runs.
func kubeReach(env map[string]string, home string) string {
	kc, set := env["KUBECONFIG"]
	if !set || strings.TrimSpace(kc) == "" {
		return "its unit sets no KUBECONFIG, so kubectl and helm in it fall back to ~/.kube/config"
	}
	for _, name := range []string{"KUBECONFIG", execx.KubeconfigOptIn} {
		for p := range strings.SplitSeq(env[name], string(os.PathListSeparator)) {
			if p == "" {
				continue
			}
			if why := operatorKubeconfig(p, home); why != "" {
				return fmt.Sprintf("its unit's %s names %s, which %s", name, p, why)
			}
		}
	}
	if kc != os.DevNull && env[execx.KubeconfigOptIn] != kc {
		return fmt.Sprintf("its unit sets KUBECONFIG=%s without %s=%s (added by hand?): kiln hands "+
			"its runs KUBECONFIG=%s, so a k8s:// signer there reaches no cluster — reinstall with "+
			"`kiln box install --kubeconfig %s` if it needs that file", kc, execx.KubeconfigOptIn, kc, os.DevNull, kc)
	}
	return ""
}

// boxUnitPatterns are where `kiln box install` writes a box's unit.
func boxUnitPatterns(home string) []string {
	return []string{
		filepath.Join(home, "Library", "LaunchAgents", boxLabelPrefix+"*.plist"),
		filepath.Join(home, ".config", "systemd", "user", boxLabelPrefix+"*.service"),
	}
}

func boxUnits(home string) []string {
	var units []string
	for _, pattern := range boxUnitPatterns(home) {
		found, err := filepath.Glob(pattern)
		if err == nil {
			units = append(units, found...)
		}
	}
	return units
}

func boxUnitName(unit string) string {
	return strings.TrimPrefix(strings.TrimSuffix(filepath.Base(unit), filepath.Ext(unit)), boxLabelPrefix)
}

// checkBoxKube is doctor's look at what every installed box can reach in
// the way of a cluster. Of each unit it reads KUBECONFIG and KILN_KUBECONFIG,
// which are paths, and nothing else.
func (r *doctorReport) checkBoxKube(home string) {
	// Boxes that run as their own user (ADR 0015) count too.
	units := append(boxUnits(home), systemUnits(boxSystemUnitDirs)...)
	_, statErr := os.Stat(defaultKubeconfig(home))
	haveDefault := statErr == nil
	if len(units) == 0 && !haveDefault {
		return
	}

	r.section("cluster access")
	for _, unit := range units {
		name := boxUnitName(unit)
		env, err := unitEnvironment(unit)
		if err != nil {
			r.note("box %s: cannot read its unit %s: %v", name, unit, err)
			continue
		}
		if why := kubeReach(env, home); why != "" {
			dir, _ := unitWorkdir(unit)
			r.warn("box %s: %s — run `kiln box install` in %s again so the unit pins "+
				"KUBECONFIG (add --kubeconfig <file> for a box that needs one cluster)", name, why, dir)
			continue
		}
		if opt := env[execx.KubeconfigOptIn]; opt != "" {
			r.ok("box %s: its runs use only the opted-in kubeconfig %s", name, opt)
		} else {
			r.ok("box %s: KUBECONFIG=%s, its runs reach no cluster", name, env["KUBECONFIG"])
		}
	}
	if haveDefault {
		r.warn("~/.kube/config exists and boxes run as you: the KUBECONFIG pin stops an accidental "+
			"fallback, not a hostile pull request — on macOS a fork's gate keeps your HOME, so it can "+
			"run `env -u KUBECONFIG kubectl …` or mint access from ~/.aws, ~/.config/gcloud or ~/.azure. "+
			"Only running boxes as a separate user, or keeping production credentials off this "+
			"account, stops that (%s is what runs get)", os.DevNull)
	}
}

// checkK8sSignerKube reports a k8s:// signing key that this repository's box
// cannot reach: kiln hands cosign only the opted-in kubeconfig, and the box's
// unit, not this shell, says whether there is one.
func (r *doctorReport) checkK8sSignerKube(home, dir string) {
	var found bool
	for _, unit := range append(boxUnits(home), systemUnits(boxSystemUnitDirs)...) {
		workdir, err := unitWorkdir(unit)
		if err != nil || !sameDir(workdir, dir) {
			continue
		}
		found = true
		name := boxUnitName(unit)
		env, err := unitEnvironment(unit)
		if err != nil {
			r.note("box %s: cannot read its unit %s: %v", name, unit, err)
			continue
		}
		if opt := env[execx.KubeconfigOptIn]; opt != "" {
			r.ok("box %s: cosign reaches the k8s:// key through the opted-in kubeconfig %s", name, opt)
			continue
		}
		r.warn("box %s: k8s:// signing with no %s in its unit: kiln gives cosign KUBECONFIG=%s, so "+
			"signing reaches no cluster — run `kiln box install --kubeconfig <file>` in %s, with a "+
			"least-privilege kubeconfig that can read the signing secret", name, execx.KubeconfigOptIn, os.DevNull, dir)
	}
	if !found {
		r.note("no box is installed for %s; one that signs with k8s:// needs `kiln box install "+
			"--kubeconfig <file>`, and kiln run from a shell needs %s exported", dir, execx.KubeconfigOptIn)
	}
}

func sameDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// previousOptIn is the kubeconfig the unit already installed for this box
// opted into, when this install does not: reinstalling without --kubeconfig
// drops it, and a signer box loses its cluster without a word.
func (a *agent) previousOptIn() string {
	if a.env[execx.KubeconfigOptIn] != "" {
		return ""
	}
	path := a.unit
	if a.goos == "linux" {
		path = a.servicePath()
	}
	env, err := unitEnvironment(path)
	if err != nil {
		return ""
	}
	return env[execx.KubeconfigOptIn]
}

var plistEnvDict = regexp.MustCompile(`(?s)<key>EnvironmentVariables</key>\s*<dict>(.*?)</dict>`)

var plistEnvEntry = regexp.MustCompile(`<key>([^<]*)</key>\s*(?:<string>([^<]*)</string>|<string\s*/>)`)

// unitEnvironment reads the environment a launchd plist or a systemd unit
// gives its job.
//
// For systemd it reads every assignment on each Environment= line, quoted
// or not, and the KEY=VALUE lines of each EnvironmentFile= (a leading "-"
// marks one that may be missing), which systemd applies after Environment=.
// It does not expand specifiers such as %h, or variables inside values.
func unitEnvironment(unit string) (map[string]string, error) {
	raw, err := os.ReadFile(unit) //nolint:gosec // a unit file kiln installed, found by its label
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	if strings.HasSuffix(unit, ".plist") {
		dict := plistEnvDict.FindSubmatch(raw)
		if dict == nil {
			return env, nil
		}
		for _, m := range plistEnvEntry.FindAllSubmatch(dict[1], -1) {
			env[html.UnescapeString(string(m[1]))] = html.UnescapeString(string(m[2]))
		}
		return env, nil
	}

	var files []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if v, ok := strings.CutPrefix(line, "Environment="); ok {
			for _, assignment := range systemdWords(v) {
				if name, value, ok := strings.Cut(assignment, "="); ok {
					env[name] = value
				}
			}
		} else if v, ok := strings.CutPrefix(line, "EnvironmentFile="); ok {
			files = append(files, strings.TrimSpace(v))
		}
	}
	if err := sc.Err(); err != nil {
		return nil, errors.Join(errors.New("read unit"), err)
	}
	for _, f := range files {
		optional := strings.HasPrefix(f, "-")
		f = strings.TrimPrefix(f, "-")
		if err := readEnvironmentFile(f, env); err != nil && (!optional || !errors.Is(err, os.ErrNotExist)) {
			return nil, fmt.Errorf("EnvironmentFile=%s: %w", f, err)
		}
	}
	return env, nil
}

// readEnvironmentFile adds a systemd EnvironmentFile's KEY=VALUE lines to
// env. Blank lines and lines starting with # or ; are comments.
func readEnvironmentFile(path string, env map[string]string) error {
	raw, err := os.ReadFile(path) //nolint:gosec // a file the box's own unit names
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		env[strings.TrimSpace(name)] = value
	}
	return nil
}

// systemdWords splits an Environment= value into its assignments: separated
// by whitespace, each optionally in double or single quotes, with backslash
// escapes inside double quotes and outside quotes.
func systemdWords(s string) []string {
	words, _ := systemdWordsChecked(s)
	return words
}

// systemdWordsChecked is systemdWords, saying when a quote or an escape is
// left open at the end of the line.
func systemdWordsChecked(s string) ([]string, error) {
	var (
		words []string
		cur   strings.Builder
		in    bool
		quote rune
		esc   bool
	)
	for _, c := range s {
		switch {
		case esc:
			cur.WriteRune(c)
			esc = false
		case c == '\\' && quote != '\'':
			esc, in = true, true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				cur.WriteRune(c)
			}
		case c == '"' || c == '\'':
			quote, in = c, true
		case c == ' ' || c == '\t':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(c)
			in = true
		}
	}
	if in {
		words = append(words, cur.String())
	}
	if quote != 0 || esc {
		return words, errors.New("a quote or an escape is left open")
	}
	return words, nil
}
