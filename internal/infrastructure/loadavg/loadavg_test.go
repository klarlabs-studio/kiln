package loadavg

import (
	"math"
	"runtime"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
)

var _ ports.MachineLoad = System{}

// The real reading, on the platforms kiln runs boxes on: a finite,
// non-negative number. Its value depends on the machine, so nothing more.
func TestSystemReadsTheLoad(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no load average on " + runtime.GOOS)
	}
	v, err := System{}.PerCore()
	if err != nil {
		t.Fatalf("PerCore: %v", err)
	}
	if v < 0 || v > 1000 {
		t.Fatalf("PerCore = %v, want a plausible load per core", v)
	}
}

func TestPerCoreDividesByTheCPUs(t *testing.T) {
	for _, tt := range []struct {
		one     float64
		cpus    int
		want    float64
		wantErr bool
	}{
		{69.82, 10, 6.982, false},
		{0, 8, 0, false},
		{3, 0, 0, true},
		{-1, 4, 0, true},
	} {
		got, err := perCore(tt.one, tt.cpus)
		if (err != nil) != tt.wantErr || (!tt.wantErr && math.Abs(got-tt.want) > 1e-9) {
			t.Errorf("perCore(%v, %d) = %v, %v; want %v, error %v", tt.one, tt.cpus, got, err, tt.want, tt.wantErr)
		}
	}
}
