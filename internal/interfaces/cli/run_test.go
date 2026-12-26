package cli

import (
	"slices"
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/domain/isolation"
)

// `kiln run --ref refs/pull/50/head` already names the pull request, and
// without --pr kiln could not look it up, so a same-repo PR re-run by hand was
// gated as a fork: no dependencies, no skip, exit 78. Found re-running a box's
// PR; the ref alone must be enough.
func TestPRNumberComesFromThePullRef(t *testing.T) {
	tests := []struct {
		ref  string
		flag int
		want int
	}{
		{"refs/pull/50/head", 0, 50},
		{"refs/pull/50/head", 50, 50},
		{"", 7, 7},
		{"refs/heads/main", 0, 0},
		{"refs/pull/50/merge", 0, 0},
		{"refs/pull/0/head", 0, 0},
		{"refs/pull/-3/head", 0, 0},
		{"refs/pull/x/head", 0, 0},
	}
	for _, tt := range tests {
		got, err := prNumber(tt.ref, tt.flag)
		if err != nil {
			t.Errorf("prNumber(%q, %d): %v", tt.ref, tt.flag, err)
			continue
		}
		if got != tt.want {
			t.Errorf("prNumber(%q, %d) = %d, want %d", tt.ref, tt.flag, got, tt.want)
		}
	}
}

// A ref and a --pr that disagree are a typo in one of them, and guessing which
// would mean looking up the wrong pull request's fork status.
func TestPRNumberRefusesADisagreement(t *testing.T) {
	_, err := prNumber("refs/pull/51/head", 50)
	if err == nil || !strings.Contains(err.Error(), "51") || !strings.Contains(err.Error(), "50") {
		t.Errorf("want a refusal naming both numbers, got %v", err)
	}
}

// --replace-unproven is the operator's, for a tag's release only (#374):
// a comma list of images, each with the exact digest it replaces, as the
// refusal named it; never a bare image, never an empty name.
func TestReplaceUnprovenNames(t *testing.T) {
	d := "sha256:" + strings.Repeat("4", 64)
	for _, tc := range []struct {
		flag  string
		event isolation.Event
		want  []string
		err   string
	}{
		{flag: "", event: isolation.EventTag},
		{flag: "ghcr.io/a/api@" + d, event: isolation.EventTag, want: []string{"ghcr.io/a/api@" + d}},
		{flag: " ghcr.io/a/api@" + d + " , ghcr.io/a/web@" + d + " ", event: isolation.EventTag,
			want: []string{"ghcr.io/a/api@" + d, "ghcr.io/a/web@" + d}},
		{flag: "ghcr.io/a/api", event: isolation.EventTag, err: "the digest it replaces"},
		{flag: "ghcr.io/a/api@sha256:44", event: isolation.EventTag, err: "the digest it replaces"},
		{flag: "@" + d, event: isolation.EventTag, err: "the digest it replaces"},
		{flag: "ghcr.io/a/api@" + d + ",,", event: isolation.EventTag, err: "empty"},
		{flag: "ghcr.io/a/api@" + d, event: isolation.EventPush, err: "only to a tag's release"},
	} {
		got, err := replaceUnproven(tc.flag, tc.event)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("replaceUnproven(%q, %s) = %v, %v; want an error containing %q", tc.flag, tc.event, got, err, tc.err)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("replaceUnproven(%q, %s) = %v, %v; want %v", tc.flag, tc.event, got, err, tc.want)
		}
	}
}
