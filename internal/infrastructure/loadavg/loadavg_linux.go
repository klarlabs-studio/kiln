package loadavg

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// oneMinute reads the first field of /proc/loadavg.
func oneMinute() (float64, error) {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, fmt.Errorf("loadavg: %w", err)
	}
	return parseLinux(string(raw))
}

func parseLinux(s string) (float64, error) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, fmt.Errorf("loadavg: empty /proc/loadavg")
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("loadavg: /proc/loadavg: %w", err)
	}
	return v, nil
}
