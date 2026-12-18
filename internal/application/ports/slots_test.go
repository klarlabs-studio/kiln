package ports

import "testing"

// A queue file's name carries its entry's priority (lock/queue.go), so the
// values are on disk: renumbering one would put a waiting entry in another
// place in line after an upgrade (#248).
func TestQueuePrioritiesKeepTheirOnDiskValues(t *testing.T) {
	cases := []struct {
		name string
		got  QueuePriority
		want int
	}{
		{"trunk", PriorityTrunk, 0},
		{"change", PriorityChange, 1},
		{"retry", PriorityRetry, 2},
		{"background", PriorityBackground, 3},
	}
	for _, c := range cases {
		if int(c.got) != c.want {
			t.Errorf("%s priority = %d, want %d", c.name, c.got, c.want)
		}
	}
}
