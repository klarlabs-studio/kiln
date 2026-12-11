package daemon

import (
	"errors"
	"net/http"

	"go.klarlabs.de/kiln/internal/boot"
)

// writeClaimError answers a refused event claim (boot.CheckClaim): 403 when
// the clone contradicts it, 400 when it cannot be checked.
func writeClaimError(w http.ResponseWriter, err error) {
	var claim *boot.ClaimError
	if errors.As(err, &claim) {
		status := http.StatusBadRequest
		if claim.Refused {
			status = http.StatusForbidden
		}
		writeError(w, status, claim.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}
