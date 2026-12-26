package isolation

import "testing"

// The table in the design doc, transcribed. If a row here ever changes, that is
// a security decision and must be a deliberate one.
func TestForMatchesTheMatrix(t *testing.T) {
	tests := []struct {
		name  string
		event Event
		fork  bool
		want  Policy
	}{
		{"fork PR gets nothing", EventPullRequest, true, Policy{}},
		{"same-repo PR may skip and use installed dependencies", EventPullRequest, false, Policy{Skip: true, Dependencies: true}},
		{"push gets everything", EventPush, false, Policy{Secrets: true, Publish: true, Skip: true, Dependencies: true}},
		{"tag gets everything", EventTag, false, Policy{Secrets: true, Publish: true, Skip: true, Dependencies: true}},
		{"push fork flag is irrelevant", EventPush, true, Policy{Secrets: true, Publish: true, Skip: true, Dependencies: true}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := For(tt.event, tt.fork); got != tt.want {
				t.Errorf("For(%s, fork=%v) = %+v, want %+v", tt.event, tt.fork, got, tt.want)
			}
		})
	}
}

func TestUnknownEventDeniesEverything(t *testing.T) {
	for _, fork := range []bool{true, false} {
		if got := For(Event("workflow_dispatch"), fork); got != (Policy{}) {
			t.Errorf("unknown event (fork=%v) = %+v, want deny-all", fork, got)
		}
	}
}

func TestZeroPolicyIsDenyAll(t *testing.T) {
	var p Policy
	if p.Secrets || p.Publish || p.Skip || p.Dependencies {
		t.Error("the zero Policy must permit nothing")
	}
}

func TestParseEvent(t *testing.T) {
	for _, ok := range []string{"pull_request", "push", "tag"} {
		if _, valid := ParseEvent(ok); !valid {
			t.Errorf("ParseEvent(%q) rejected a known event", ok)
		}
	}
	for _, bad := range []string{"", "PUSH", "release", "pull-request"} {
		if _, valid := ParseEvent(bad); valid {
			t.Errorf("ParseEvent(%q) accepted an unknown event", bad)
		}
	}
}

// Confinement follows the secrets row, not a flag of its own: every run that
// is denied the operator's environment is code the operator did not vouch
// for, so it is also denied the operator's disk (#66 split 7). A field that
// could drift from Secrets would let a policy exist that withholds the token
// in the environment and leaves the token file readable.
func TestEveryRunWithoutSecretsIsConfined(t *testing.T) {
	for _, event := range []Event{EventPullRequest, EventPush, EventTag, Event("workflow_dispatch")} {
		for _, fork := range []bool{true, false} {
			p := For(event, fork)
			if p.Confined() == p.Secrets {
				t.Errorf("For(%s, fork=%v): Confined()=%v with Secrets=%v", event, fork, p.Confined(), p.Secrets)
			}
		}
	}
}

// #339: every run with secrets, or that may publish, builds with its own
// caches. The policy, so the event, decides it: a pull request, fork or not,
// never needs them (its home is a scratch), and an unknown event is denied
// everything already.
func TestARunThatMayPublishOrHoldsSecretsBuildsWithFreshCaches(t *testing.T) {
	for _, event := range []Event{EventPullRequest, EventPush, EventTag, Event("workflow_dispatch")} {
		for _, fork := range []bool{true, false} {
			p := For(event, fork)
			want := event == EventPush || event == EventTag
			if p.FreshCaches() != want {
				t.Errorf("For(%s, fork=%v).FreshCaches() = %v, want %v", event, fork, p.FreshCaches(), want)
			}
		}
	}
	for _, p := range []Policy{{Secrets: true}, {Publish: true}, {Secrets: true, Dependencies: true}} {
		if !p.FreshCaches() {
			t.Errorf("%+v: a run with secrets or that may publish must build with fresh caches", p)
		}
	}
}
