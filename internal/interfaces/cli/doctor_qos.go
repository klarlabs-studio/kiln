package cli

import (
	"bytes"
	"encoding/xml"
	"os"
	"strings"
)

// plistTopString is the string value of key in a plist's top-level dict,
// and whether it is there. Only the top level: a key of the same name in a
// nested dict, such as an environment variable called ProcessType in
// EnvironmentVariables, is not the unit's own (#299 review).
func plistTopString(raw []byte, key string) (string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	depth := 0 // nesting of dict and array; the top-level dict is 1
	wantValue := false
	for {
		tok, err := dec.Token()
		if err != nil { // io.EOF included: the key is not there
			return "", false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch name := t.Name.Local; {
			case wantValue:
				// The element after the key is its value, whatever it is.
				var v string
				if name != "string" || dec.DecodeElement(&v, &t) != nil {
					return "", false
				}
				return strings.TrimSpace(v), true
			case name == "dict" || name == "array":
				depth++
			case depth == 1 && name == "key":
				var k string
				if dec.DecodeElement(&k, &t) != nil {
					return "", false
				}
				wantValue = strings.TrimSpace(k) == key
			}
		case xml.EndElement:
			if n := t.Name.Local; n == "dict" || n == "array" {
				depth--
			}
		}
	}
}

// checkBoxQoS names the QoS each macOS box's gates really get, which is not
// the name of the unit's ProcessType (#349, measured on macOS 27):
//   - Standard, or none: launchd holds everything the job starts at utility,
//     and a child can't leave it. kiln writes Standard (#212), so a reinstall
//     doesn't change it; only Interactive gives default, which also lets
//     gates compete with the operator's own programs: the operator's choice.
//   - Interactive: default.
//   - Background, Adaptive: a background role, on efficiency cores with
//     throttled I/O and coalesced timers. A wall-clock-bounded test in a gate
//     (a test with a 5 s bound on git) then fails below the oversubscription mark,
//     where kiln counts it as a real failure. A box installed before #212
//     keeps Background until it is installed again.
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
		if v, ok := plistTopString(raw, "ProcessType"); ok {
			kind = v
		}
		switch kind {
		case "Interactive":
			r.ok("box %s: gates run at default QoS (ProcessType Interactive)", name)
		case "Background", "Adaptive":
			r.warn("box %s: its unit runs gates in a background role (ProcessType %s), on efficiency cores with throttled I/O, so "+
				"time-bounded tests fail on a busy Mac (#212) — install it again: %s", name, kind, qosFix(raw))
		default:
			r.warn("box %s: gates run at utility QoS: launchd holds everything a gate starts there with ProcessType %s, "+
				"and only Interactive gives default (#349)", name, kind)
		}
	}
}

// qosFix is the install that rewrites a box's unit: a daemon that runs as
// its own user (ADR 0017) is installed again as that user, in its
// directory; an operator's LaunchAgent with a plain kiln box install.
func qosFix(raw []byte) string {
	user, ok := plistTopString(raw, "UserName")
	if !ok || user == "" {
		return "kiln box install"
	}
	cmd := "kiln box install --user " + shellWord(user)
	if dir, ok := plistTopString(raw, "WorkingDirectory"); ok && dir != "" {
		cmd += " --dir " + shellWord(dir)
	}
	return cmd
}
