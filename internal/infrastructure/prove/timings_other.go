//go:build !unix

package prove

import (
	"errors"
	"os"
)

// openTimings refuses where kiln cannot open the file without following a
// link or blocking: no timings are recorded there.
func openTimings(string) (*os.File, error) {
	return nil, errors.New("timings are read on unix only")
}
