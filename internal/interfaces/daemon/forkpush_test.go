package daemon

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// Review of #240, S1, at the surface that reached it: POST /v1/run with a
// push and "fork": true built and published with the box's secrets on a
// skip nobody confirmed. It is refused before anything runs.
func TestAPushClaimedAsAForkDoesNotRun(t *testing.T) {
	srv, _ := newServer(t)
	rec := do(t, srv, http.MethodPost, "/v1/run",
		[]byte(`{"sha":"HEAD","event":"push","ref":"refs/heads/main","fork":true}`), bearer())
	var out struct {
		Succeeded bool   `json:"succeeded"`
		Error     string `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Succeeded || !strings.Contains(out.Error, "cannot be a fork") {
		t.Errorf("code %d: %s", rec.Code, rec.Body.String())
	}
}
