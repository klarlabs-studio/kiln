package cli

import (
	"os"
	"regexp"
)

// plistProcessType is a launchd unit's ProcessType.
var plistProcessType = regexp.MustCompile(`<key>ProcessType</key>\s*<string>([^<]*)</string>`)

// checkBoxQoS names each macOS box whose unit runs its gates at Background
// QoS (#212). launchd confines a Background job, and everything it starts,
// to efficiency cores, throttles its I/O and coalesces its timers; a
// wall-clock-bounded test in a gate (netrun's 5 s git bound) then fails
// below the oversubscription mark, where kiln counts it as a real failure.
// kiln writes Standard since #212; a box installed before keeps Background
// until it is installed again.
func (r *doctorReport) checkBoxQoS(h boxHost) {
	if h.goos != "darwin" {
		return
	}
	units := append(operatorUnits(h.home), systemUnits(h.systemDirs)...)
	if len(units) == 0 {
		return
	}
	r.section("box QoS")
	for _, unit := range units {
		name := boxUnitName(unit)
		raw, err := os.ReadFile(unit) //nolint:gosec // a unit file kiln installed, found by its label
		if err != nil {
			r.note("box %s: cannot read its unit %s: %v", name, unit, err)
			continue
		}
		kind := "Standard"
		if m := plistProcessType.FindSubmatch(raw); m != nil {
			kind = string(m[1])
		}
		if kind == "Background" {
			r.warn("box %s: its unit runs gates at Background QoS, on efficiency cores with throttled I/O, so "+
				"time-bounded tests fail on a busy Mac (#212) — install it again: kiln box install", name)
			continue
		}
		r.ok("box %s: gates run at %s QoS", name, kind)
	}
}
