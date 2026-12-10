package loadavg

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/sys/unix"
)

// oneMinute reads vm.loadavg: struct loadavg { fixpt_t ldavg[3]; long
// fscale; }, three uint32 fixed-point averages, four bytes of padding, and
// the int64 scale. Every Mac kiln runs on is little-endian.
func oneMinute() (float64, error) {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return 0, fmt.Errorf("loadavg: vm.loadavg: %w", err)
	}
	return parseDarwin(raw)
}

func parseDarwin(raw []byte) (float64, error) {
	if len(raw) < 24 {
		return 0, fmt.Errorf("loadavg: vm.loadavg is %d bytes, want 24", len(raw))
	}
	scale := int64(binary.LittleEndian.Uint64(raw[16:24]))
	if scale <= 0 {
		return 0, fmt.Errorf("loadavg: vm.loadavg scale %d", scale)
	}
	return float64(binary.LittleEndian.Uint32(raw[0:4])) / float64(scale), nil
}
