package github

import (
	"encoding/base64"
	"net/http"
	"testing"
)

// #351: a refused box reads its branch head from the API.
func TestBranchHeadReadsTheRefFromTheAPI(t *testing.T) {
	const sha = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/repos/klarlabs-studio/kiln/git/ref/heads/release/1.x" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"ref":"refs/heads/release/1.x","object":{"type":"commit","sha":"` + sha + `"}}`))
	})
	got, err := client.BranchHead(t.Context(), "release/1.x")
	if err != nil || got != sha {
		t.Errorf("BranchHead = %q, %v; want %s", got, err, sha)
	}
}

func TestBranchHeadRefusesWhatIsNotACommitID(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"object":{"sha":"--upload-pack=x"}}`))
	})
	if got, err := client.BranchHead(t.Context(), "main"); err == nil {
		t.Errorf("BranchHead = %q, want an error", got)
	}
}

// A commit's file comes decoded; a file the commit does not have is not
// found, not an error; anything else is.
func TestFileAtReadsACommitsFile(t *testing.T) {
	const sha = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	body := "status:\n  enabled: true\n"
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/klarlabs-studio/kiln":
			_, _ = w.Write([]byte(`{"full_name":"klarlabs-studio/kiln"}`))
		case r.URL.Path == "/repos/klarlabs-studio/kiln/contents/.warden.yaml" && r.URL.Query().Get("ref") == sha:
			_, _ = w.Write([]byte(`{"type":"file","encoding":"base64","content":"` + enc[:8] + `\n` + enc[8:] + `"}`))
		case r.URL.Path == "/repos/klarlabs-studio/kiln/contents/docs":
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	})
	got, found, err := client.FileAt(t.Context(), sha, ".warden.yaml")
	if err != nil || !found || string(got) != body {
		t.Errorf("FileAt = %q, %v, %v; want the file", got, found, err)
	}
	if _, found, err := client.FileAt(t.Context(), sha, ".warden.yml"); err != nil || found {
		t.Errorf("a missing file: found %v, err %v; want not found", found, err)
	}
	if _, _, err := client.FileAt(t.Context(), sha, "docs"); err == nil {
		t.Error("a directory read as a file")
	}
}
