package provenance

import (
	"strings"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// kiln#239: a lent proof's tree-scope checks are bound to the note object
// kiln lends, through warden verify --note-object (warden#449).

// pinnedNote is the note object a lend pins.
const pinnedNote = "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"

// noteObjectHelp is the line of `warden verify -h` a warden that pins a note
// object and hash-verifies it prints (warden#455).
const noteObjectHelp = "\n  -note-object string\n    \twith --proof-key tree or equivalent: the full object id of the one note a proof may be lent from; it is read from the object store, never from refs/notes/warden, in one read that is hash-verified (bytes that do not hash to the id are refused, and --json reports proven_note_hash_verified: true, kiln#239) ..."

// unverifiedNoteObjectHelp is the same line from warden#449, which read the
// pinned object without checking that its bytes hash to its id.
const unverifiedNoteObjectHelp = "\n  -note-object string\n    \twith --proof-key tree or equivalent: the full object id of the one note a proof may be lent from; it is read from the object store, never from refs/notes/warden ..."

// withNote is a verdict that names the note object warden judged and says
// it hash-verified it (warden#455).
func withNote(verdict, note string) string {
	return withNoteVerified(verdict, note, `,"proven_note_hash_verified":true`)
}

// withNoteVerified names note as judged, with hashVerified as the
// proven_note_hash_verified member it adds ("" for none).
func withNoteVerified(verdict, note, hashVerified string) string {
	return strings.Replace(verdict, `"proven_commit"`, `"proven_note":"`+note+`"`+hashVerified+`,"proven_commit"`, 1)
}

// pinning is one proof key's adapter, as the pin tests drive it.
type pinning struct {
	help    string
	verdict func(proven string) string
	verify  func(t *testing.T, fake *execx.Fake, note string) ports.ProvenanceResult
}

func pinningKeys() map[string]pinning {
	return map[string]pinning{
		"tree": {
			help:    excludeHelp,
			verdict: reused,
			verify: func(t *testing.T, fake *execx.Fake, note string) ports.ProvenanceResult {
				return treeWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, runnerKey, nil, note, "origin", "main", "")
			},
		},
		"equivalent": {
			help:    equivalentHelp,
			verdict: lent,
			verify: func(t *testing.T, fake *execx.Fake, note string) ports.ProvenanceResult {
				return equivalentWarden(fake, "KEY1").Verify(t.Context(), "/repo", mergeSHA, nil, note, "origin", "main")
			},
		},
	}
}

func provenOf(k pinning) string {
	if strings.Contains(k.verdict(""), `"proof_key":"tree"`) {
		return headSHA
	}
	return mergeResult
}

// A pinned verify names the object to warden, and stands only when warden
// names that same object back as the one it judged.
func TestAPinnedVerifyJudgesThatNoteObject(t *testing.T) {
	for name, k := range pinningKeys() {
		t.Run(name, func(t *testing.T) {
			proven := provenOf(k)
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: k.help + noteObjectHelp}).
				On("warden verify --commit", execx.Response{Stdout: withNote(k.verdict(proven), pinnedNote)})

			got := k.verify(t, fake, pinnedNote)

			if !got.Skip() || got.ProvenCommit != proven || got.ProvenNote != pinnedNote {
				t.Fatalf("verdict = %+v, want lent from %s, note %s", got, proven, pinnedNote)
			}
			if line := fake.Find("warden verify --commit").String(); !strings.Contains(line, "--note-object "+pinnedNote) {
				t.Errorf("verify does not pin the note: %s", line)
			}
		})
	}
}

// An unpinned verify sends no pin, whatever warden supports.
func TestAnUnpinnedVerifySendsNoPin(t *testing.T) {
	for name, k := range pinningKeys() {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: k.help + noteObjectHelp}).
				On("warden verify --commit", execx.Response{Stdout: k.verdict(provenOf(k))})

			if got := k.verify(t, fake, ""); !got.Skip() || got.ProvenNote != "" {
				t.Fatalf("verdict = %+v, want lent with no note named", got)
			}
			if line := fake.Find("warden verify --commit").String(); strings.Contains(line, "--note-object") {
				t.Errorf("an unpinned verify pinned a note: %s", line)
			}
		})
	}
}

// A warden before warden#449 cannot pin: it is not asked, and nothing is
// lent, so the gate runs in full.
func TestAWardenThatCannotPinLendsNothing(t *testing.T) {
	for name, k := range pinningKeys() {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: k.help}).
				On("warden verify --commit", execx.Response{Stdout: withNote(k.verdict(provenOf(k)), pinnedNote)})

			got := k.verify(t, fake, pinnedNote)

			if got.Skip() || !strings.Contains(got.Reason, "--note-object") || !strings.Contains(got.Reason, "upgrade warden") {
				t.Errorf("verdict = %+v, want a reprove that says warden has no --note-object", got)
			}
			if fake.Ran("warden verify --commit") {
				t.Errorf("asked a warden that cannot pin: %s", fake.Transcript())
			}
		})
	}
}

// Anything but the pinned object named back lends nothing: no object, an
// abbreviation of it, or another one.
func TestAPinnedVerdictOnAnotherObjectLendsNothing(t *testing.T) {
	for name, k := range pinningKeys() {
		for what, named := range map[string]string{
			"none":         "",
			"abbreviated":  pinnedNote[:12],
			"another note": strings.Repeat("b", 40),
		} {
			t.Run(name+"/"+what, func(t *testing.T) {
				verdict := k.verdict(provenOf(k))
				if named != "" {
					verdict = withNote(verdict, named)
				}
				fake := execx.NewFake().
					On("warden verify -h", execx.Response{ExitCode: 2, Stderr: k.help + noteObjectHelp}).
					On("warden verify --commit", execx.Response{Stdout: verdict})

				if got := k.verify(t, fake, pinnedNote); got.Skip() {
					t.Errorf("lent on a verdict naming %q: %+v", named, got)
				}
			})
		}
	}
}

// A pin is never passed on unchecked: anything but a full object id could
// be read by warden as a revision or an option.
func TestAMalformedPinIsRefused(t *testing.T) {
	for name, k := range pinningKeys() {
		for _, bad := range []string{"HEAD", "--all", pinnedNote[:12], strings.ToUpper(pinnedNote), " "} {
			t.Run(name+"/"+bad, func(t *testing.T) {
				fake := execx.NewFake().
					On("warden verify -h", execx.Response{ExitCode: 2, Stderr: k.help + noteObjectHelp}).
					On("warden verify --commit", execx.Response{Stdout: withNote(k.verdict(provenOf(k)), bad)})

				if got := k.verify(t, fake, bad); got.Skip() {
					t.Errorf("pin %q: lent %+v", bad, got)
				}
				if fake.Ran("warden verify --commit") {
					t.Errorf("asked warden with pin %q: %s", bad, fake.Transcript())
				}
			})
		}
	}
}

// kiln#239, warden#455: git does not hash-check a loose object it reads, so
// a warden that reads the pinned object without checking its bytes against
// its id can judge another note planted under that id. A loan stands only
// on a verdict that says the pinned object was hash-verified: the member
// missing, false, or true of another note lends nothing.
func TestAPinnedVerdictMustSayThePinnedNoteWasHashVerified(t *testing.T) {
	for name, k := range pinningKeys() {
		for what, verdict := range map[string]string{
			"missing":              withNoteVerified(k.verdict(provenOf(k)), pinnedNote, ""),
			"false":                withNoteVerified(k.verdict(provenOf(k)), pinnedNote, `,"proven_note_hash_verified":false`),
			"not a boolean":        withNoteVerified(k.verdict(provenOf(k)), pinnedNote, `,"proven_note_hash_verified":"true"`),
			"true of another note": withNote(k.verdict(provenOf(k)), strings.Repeat("b", 40)),
			"true, no note named":  strings.Replace(k.verdict(provenOf(k)), `"proven_commit"`, `"proven_note_hash_verified":true,"proven_commit"`, 1),
		} {
			t.Run(name+"/"+what, func(t *testing.T) {
				fake := execx.NewFake().
					On("warden verify -h", execx.Response{ExitCode: 2, Stderr: k.help + noteObjectHelp}).
					On("warden verify --commit", execx.Response{Stdout: verdict})

				if got := k.verify(t, fake, pinnedNote); got.Skip() {
					t.Errorf("lent on %s: %+v", verdict, got)
				}
			})
		}
	}
}

// A warden whose -note-object does not say it hash-verifies the object
// (warden#449, before #455) is not asked to pin: nothing is lent, and the
// reason says to upgrade warden.
func TestAWardenThatDoesNotHashVerifyThePinLendsNothing(t *testing.T) {
	for name, k := range pinningKeys() {
		t.Run(name, func(t *testing.T) {
			fake := execx.NewFake().
				On("warden verify -h", execx.Response{ExitCode: 2, Stderr: k.help + unverifiedNoteObjectHelp}).
				On("warden verify --commit", execx.Response{Stdout: withNote(k.verdict(provenOf(k)), pinnedNote)})

			got := k.verify(t, fake, pinnedNote)

			if got.Skip() || !strings.Contains(got.Reason, "hash-verif") || !strings.Contains(got.Reason, "upgrade warden") {
				t.Errorf("verdict = %+v, want a reprove that says warden does not hash-verify the pinned note", got)
			}
			if fake.Ran("warden verify --commit") {
				t.Errorf("asked a warden that does not hash-verify the pin: %s", fake.Transcript())
			}
		})
	}
}
