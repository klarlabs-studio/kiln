package cli

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// checkGitGuardDirs reports boxes of one user that keep their git guard
// records in different directories, and units whose KILN_GITGUARD_DIR is
// not absolute (#266).
//
// A trusted run checks the user's global git configuration against every
// record in its own directory: that is how one box's untrusted run planting
// ~/.gitconfig stops another box's trusted run. A box whose records are
// elsewhere is invisible to the others, and they to it.
func (r *doctorReport) checkGitGuardDirs(h boxHost) {
	type box struct{ name, dir string }
	byUser := map[string][]box{}
	add := func(unit, runAs, home string) {
		name := boxUnitName(unit)
		env, err := unitEnvironment(unit)
		if err != nil {
			r.note("box %s: cannot read its unit %s: %v", name, unit, err)
			return
		}
		if d := env["KILN_GITGUARD_DIR"]; d != "" && !filepath.IsAbs(d) {
			r.warn("box %s: KILN_GITGUARD_DIR=%q is not absolute, so the box refuses to start — run "+
				"kiln box install again with the directory in full, or without it", name, d)
			return
		}
		dir, ok := gitGuardDir(env, home, h.goos)
		if !ok {
			dir = "the default in " + runAs + "'s cache directory"
		}
		byUser[runAs] = append(byUser[runAs], box{name, dir})
	}
	for _, unit := range operatorUnits(h.home) {
		add(unit, h.user, h.home)
	}
	for _, unit := range systemUnits(h.systemDirs) {
		runAs, err := unitUser(unit)
		if err != nil {
			continue // checkBoxUsers says it cannot be read
		}
		if runAs == "" {
			runAs = "root"
		}
		home := ""
		if h.lookupHome != nil {
			home, _ = h.lookupHome(runAs)
		}
		add(unit, runAs, home)
	}
	for _, user := range slices.Sorted(maps.Keys(byUser)) {
		boxes := byUser[user]
		dirs := map[string]bool{}
		for _, b := range boxes {
			dirs[b.dir] = true
		}
		if len(dirs) < 2 {
			continue
		}
		where := make([]string, 0, len(boxes))
		for _, b := range boxes {
			where = append(where, fmt.Sprintf("%s: %s", b.name, b.dir))
		}
		r.warn("boxes of %s keep their git guard records in different directories (%s): a trusted run "+
			"checks the user's global git configuration only against the records in its own, so what one "+
			"box's untrusted run plants in ~/.gitconfig does not stop the others' trusted runs — give them "+
			"all one KILN_GITGUARD_DIR, or none", user, strings.Join(where, "; "))
	}
}

// gitGuardDir is the directory a box's git guard keeps its records in, from
// its unit's environment: its KILN_GITGUARD_DIR, or the default in the cache
// directory of the HOME it runs with (os.UserCacheDir's, on goos). ok is
// false when that HOME is not known.
func gitGuardDir(env map[string]string, home, goos string) (dir string, ok bool) {
	if d := env["KILN_GITGUARD_DIR"]; d != "" {
		return filepath.Clean(d), true
	}
	if h := env["HOME"]; h != "" {
		home = h
	}
	if goos != "darwin" {
		if x := env["XDG_CACHE_HOME"]; filepath.IsAbs(x) {
			return filepath.Join(x, "kiln", "gitguard"), true
		}
	}
	if !filepath.IsAbs(home) {
		return "", false
	}
	if goos == "darwin" {
		return filepath.Join(home, "Library", "Caches", "kiln", "gitguard"), true
	}
	return filepath.Join(home, ".cache", "kiln", "gitguard"), true
}
