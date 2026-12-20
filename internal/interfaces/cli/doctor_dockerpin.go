package cli

import (
	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// checkDockerPins reports, per box, the docker engine kiln box install
// pinned into its unit (#270). Since #268 a box unit without the record
// (KILN_DOCKER_ENGINE), or whose DOCKER_HOST is not the recorded engine,
// refuses every trusted run: an upgrade of kiln would stop them silently,
// box by box, until each is installed again.
func (r *doctorReport) checkDockerPins(h boxHost) {
	check := func(unit, runAs string) {
		name := boxUnitName(unit)
		env, err := unitEnvironment(unit)
		if err != nil {
			r.note("box %s: cannot read its unit %s: %v", name, unit, err)
			return
		}
		reinstall := "kiln box install"
		if runAs != "" {
			reinstall += " --user " + runAs
		}
		rec := env[containerguard.RecordVar]
		if rec == "" {
			r.warn("box %s: its unit records no docker engine (%s), so it refuses trusted runs (#268) — "+
				"reinstall it: %s", name, containerguard.RecordVar, reinstall)
			return
		}
		e := containerguard.Pinned(func(k string) string { return env[k] })
		switch {
		case e.Unresolved != "":
			r.warn("box %s: %s, so it refuses trusted runs — reinstall it: %s", name, e.Unresolved, reinstall)
		case rec == containerguard.NoEngine:
			r.ok("box %s: installed without a docker engine", name)
		default:
			r.ok("box %s: docker engine pinned at %s", name, e.Host)
		}
	}
	for _, unit := range operatorUnits(h.home) {
		check(unit, "")
	}
	for _, unit := range systemUnits(h.systemDirs) {
		runAs := unitUser(unit)
		if runAs == "" {
			runAs = "root"
		}
		check(unit, runAs)
	}
}
