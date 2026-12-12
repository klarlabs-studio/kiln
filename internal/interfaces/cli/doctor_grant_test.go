package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/github"
)

type grantFake struct {
	missing []github.Permission
	err     error
}

func (g grantFake) MissingPermissions(context.Context) ([]github.Permission, error) {
	return g.missing, g.err
}

// #170: an installation that grants less than kiln uses is a warning, not a
// failure: the box still gates and posts what the grant covers. Each
// withheld permission is named with what stops working.
func TestDoctorWarnsAboutAnInstallationThatGrantsLess(t *testing.T) {
	r := &doctorReport{}
	r.checkAppGrant(t.Context(), grantFake{missing: []github.Permission{
		{Permission: "pull_requests", Want: "write", Granted: "read"},
	}})
	out := r.String()
	for _, want := range []string{"warn", "pull_requests: read", "kiln uses write", "pull request"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q:\n%s", want, out)
		}
	}
	if r.fatal {
		t.Error("a narrower grant failed the doctor; the box still works within it")
	}

	r = &doctorReport{}
	r.checkAppGrant(t.Context(), grantFake{})
	if !strings.Contains(r.String(), "ok") {
		t.Errorf("a full grant: %s", r.String())
	}

	r = &doctorReport{}
	r.checkAppGrant(t.Context(), grantFake{err: errors.New("422")})
	if !strings.Contains(r.String(), "could not read") {
		t.Errorf("an unreadable grant: %s", r.String())
	}
}
