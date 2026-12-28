package envconfig

import (
	"strings"
	"testing"
)

// #412: KILN_RERUN_RED=idle holds red reruns; unset keeps today's
// behaviour; anything else stops boot rather than being read as either.
func TestTheRedRerunSetting(t *testing.T) {
	for _, c := range []struct {
		value string
		idle  bool
	}{{"", false}, {"idle", true}, {"\tidle\n", true}} {
		value, idle := c.value, c.idle
		env := LoadFrom(func(k string) string {
			if k == VarRerunRed {
				return value
			}
			return ""
		})
		if env.RerunRedWhenIdle() != idle || env.validateRerunRed() != nil {
			t.Errorf("%q: idle = %v, err = %v", value, env.RerunRedWhenIdle(), env.validateRerunRed())
		}
	}
	for _, bad := range []string{"on", "always", "IDLE"} {
		env := LoadFrom(func(k string) string {
			if k == VarRerunRed {
				return bad
			}
			return ""
		})
		if err := env.validateRerunRed(); err == nil || !strings.Contains(err.Error(), VarRerunRed) {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}
