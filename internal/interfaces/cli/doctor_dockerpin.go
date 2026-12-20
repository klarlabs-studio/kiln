package cli

import (
	"strings"

	"go.klarlabs.de/kiln/internal/infrastructure/containerguard"
)

// checkDockerPins reports, per box, the docker engine kiln box install
// pinned into its unit (#270). Since #268 a box unit without the record
// (KILN_DOCKER_ENGINE), or whose DOCKER_HOST is not the recorded engine,
// refuses every trusted run: an upgrade of kiln would stop them silently,
// box by box, until each is installed again.
func (r *doctorReport) checkDockerPins(h boxHost) {
	check := func(unit, runAs string, boxUID int) {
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
		case boxUID < 0:
			r.ok("box %s: docker engine pinned at %s", name, e.Host)
		default:
			r.checkOwnEngine(name, runAs, boxUID, e.Host)
		}
	}
	for _, unit := range operatorUnits(h.home) {
		check(unit, "", -1)
	}
	for _, unit := range systemUnits(h.systemDirs) {
		runAs := unitUser(unit)
		if runAs == "" {
			runAs = "root"
		}
		uid := -1
		if h.lookupUID != nil {
			if id, err := h.lookupUID(runAs); err == nil {
				uid = id
			}
		}
		check(unit, runAs, uid)
	}
}

// checkOwnEngine says whether a box user's engine is its own (ADR 0017): the
// box user owns its socket. An engine another account runs reaches, through
// every container the box starts, whatever that account reaches, another
// box's home or the operator's included.
func (r *doctorReport) checkOwnEngine(name, runAs string, uid int, host string) {
	socket, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		r.ok("box %s: docker engine pinned at %s (not a socket kiln can check the owner of)", name, host)
		return
	}
	owner, err := ownerUID(socket)
	switch {
	case err != nil:
		r.note("box %s: docker engine pinned at %s, whose owner cannot be read (%v)", name, host, err)
	case owner == uid:
		r.ok("box %s: docker engine pinned at %s, its own (%s's)", name, host, runAs)
	default:
		r.warn("box %s: docker engine pinned at %s, which is uid %d's, not its own: the containers it starts "+
			"reach what that account reaches (ADR 0017) — start an engine as %s and reinstall the box", name, host, owner, runAs)
	}
}
