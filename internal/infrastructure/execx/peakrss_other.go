//go:build !unix

package execx

import "os"

// peakRSSOf is unknown where the wait reports no resident peak.
func peakRSSOf(*os.ProcessState) int64 { return 0 }
