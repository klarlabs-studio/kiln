package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"testing"

	"go.klarlabs.de/kiln/internal/infrastructure/updatecheck"
	"go.klarlabs.de/kiln/internal/version"
)

func TestVersionUpdateJSONWithoutATerminal(t *testing.T) {
	plain, errOut, code := capture(t, "version")
	if plain != version.String()+"\n" || errOut != "" || code != ExitOK {
		t.Fatalf("version = (%q, %q, %d)", plain, errOut, code)
	}

	out, errOut, code := capture(t, "version", "--json")
	var got struct {
		Update struct{ Status string }
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("version --json emitted %q: %v", out, err)
	}
	if got.Update.Status != "not checked" || errOut != "" || code != ExitOK {
		t.Fatalf("version --json = (%q, %q, %d)", out, errOut, code)
	}
}

func TestInteractiveReleaseNoticeForVersionAndDoctor(t *testing.T) {
	repoWith(t, "apiVersion: kiln.klarlabs.de/v1\nkind: Pipeline\non:\n  push: [prove]\n")
	for _, args := range [][]string{{"version"}, {"doctor", "--config-only"}} {
		t.Run(args[0], func(t *testing.T) {
			plain, stderr, status := capture(t, args...)
			var out, errOut bytes.Buffer
			update := updatecheck.Result{Status: updatecheck.Available, Current: "1.4.2", Latest: "1.5.0"}
			streams := IO{
				Out: &out,
				Err: &errOut,
				checkUpdate: func(_ context.Context, build string) updatecheck.Result {
					if build != version.Build().Version {
						t.Errorf("check got the build version %q", build)
					}
					return update
				},
			}
			code := Main(t.Context(), args, streams)
			if code != status || out.String() != plain || errOut.String() != stderr+"1.5.0 is out, you have 1.4.2\n" {
				t.Fatalf("interactive %s = (%q, %q, %d)", args[0], &out, &errOut, code)
			}

			out.Reset()
			errOut.Reset()
			code = Main(t.Context(), append(slices.Clone(args), "--json"), streams)
			var got struct {
				Update updatecheck.Result
				Report string
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil {
				t.Fatalf("%s --json emitted %q: %v", args[0], &out, err)
			}
			if got.Update != update || errOut.String() != stderr || code != status {
				t.Errorf("interactive %s --json = (%q, %q, %d)", args[0], &out, &errOut, code)
			}
			if args[0] == "doctor" && got.Report != plain {
				t.Errorf("doctor JSON report = %q, want %q", got.Report, plain)
			}
		})
	}
}
