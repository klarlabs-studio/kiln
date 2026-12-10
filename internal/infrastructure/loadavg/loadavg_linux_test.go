package loadavg

import "testing"

func TestParseLinux(t *testing.T) {
	got, err := parseLinux("69.82 41.10 20.03 12/1840 98765\n")
	if err != nil || got != 69.82 {
		t.Fatalf("parseLinux = %v, %v; want 69.82", got, err)
	}
	for _, bad := range []string{"", "load"} {
		if _, err := parseLinux(bad); err == nil {
			t.Errorf("parseLinux(%q) must be an error", bad)
		}
	}
}
