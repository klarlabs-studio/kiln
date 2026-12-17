package cli

import (
	"bufio"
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

// useKubeconfig records the operator's explicit opt-in: one existing file,
// never the operator's own default kubeconfig under any name. A refused path
// leaves the empty pin in place.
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
	if isDefaultKubeconfig(abs, home) {
		return fmt.Errorf("--kubeconfig %s is your default kubeconfig (~/.kube/config): a box gets "+
			"a dedicated, least-privilege kubeconfig for the one cluster it needs, never yours", abs)
	}
	a.env["KUBECONFIG"] = abs
	a.env[execx.KubeconfigOptIn] = abs
	return nil
}

// defaultKubeconfig is where kube clients look when KUBECONFIG is unset.
func defaultKubeconfig(home string) string { return filepath.Join(home, ".kube", "config") }

// isDefaultKubeconfig reports whether path is the operator's default
// kubeconfig: by name, or the same file through a symlink or a hard link.
func isDefaultKubeconfig(path, home string) bool {
	def := defaultKubeconfig(home)
	if filepath.Clean(path) == def {
		return true
	}
	a, errA := os.Stat(path)
	b, errB := os.Stat(def)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// kubeReach says how a unit's environment leads a kube client to the
// operator's default kubeconfig, or "" when it does not.
func kubeReach(env map[string]string, home string) string {
	kc, set := env["KUBECONFIG"]
	if !set || strings.TrimSpace(kc) == "" {
		return "its unit sets no KUBECONFIG, so kubectl and helm in it fall back to ~/.kube/config"
	}
	for _, name := range []string{"KUBECONFIG", execx.KubeconfigOptIn} {
		for p := range strings.SplitSeq(env[name], string(os.PathListSeparator)) {
			if p != "" && isDefaultKubeconfig(p, home) {
				return fmt.Sprintf("its unit's %s names ~/.kube/config", name)
			}
		}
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

func boxUnitName(unit string) string {
	return strings.TrimPrefix(strings.TrimSuffix(filepath.Base(unit), filepath.Ext(unit)), boxLabelPrefix)
}

// checkBoxKube is doctor's look at what every installed box can reach in
// the way of a cluster. Of each unit it reads KUBECONFIG and KILN_KUBECONFIG,
// which are paths, and nothing else.
func (r *doctorReport) checkBoxKube(home string) {
	var units []string
	for _, pattern := range boxUnitPatterns(home) {
		found, err := filepath.Glob(pattern)
		if err == nil {
			units = append(units, found...)
		}
	}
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
		r.warn("~/.kube/config exists and boxes run as you: kiln hands every run KUBECONFIG=%s "+
			"or the opted-in file, but a step that names ~/.kube/config itself still reads it — "+
			"keep production credentials out of this account, or run boxes as a separate user", os.DevNull)
	}
}

// checkK8sSignerKube reports a k8s:// signing key with no kubeconfig to
// reach it through: kiln hands cosign only the opted-in one.
func (r *doctorReport) checkK8sSignerKube() {
	if opt := os.Getenv(execx.KubeconfigOptIn); opt != "" {
		r.ok("cosign reaches the k8s:// key through the opted-in kubeconfig %s", opt)
		return
	}
	r.warn("k8s:// signing with no %s: kiln gives cosign KUBECONFIG=%s, so signing reaches no "+
		"cluster — install the box with `kiln box install --kubeconfig <file>`, a least-privilege "+
		"kubeconfig that can read the signing secret", execx.KubeconfigOptIn, os.DevNull)
}

var plistEnvDict = regexp.MustCompile(`(?s)<key>EnvironmentVariables</key>\s*<dict>(.*?)</dict>`)

var plistEnvEntry = regexp.MustCompile(`<key>([^<]*)</key>\s*(?:<string>([^<]*)</string>|<string\s*/>)`)

// unitEnvironment reads the environment a launchd plist or a systemd unit
// gives its job.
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
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	for sc.Scan() {
		v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "Environment=")
		if !ok {
			continue
		}
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(v[1 : len(v)-1])
		}
		if name, value, ok := strings.Cut(v, "="); ok {
			env[name] = value
		}
	}
	if err := sc.Err(); err != nil {
		return nil, errors.Join(errors.New("read unit"), err)
	}
	return env, nil
}
