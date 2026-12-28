package provenance

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.klarlabs.de/kiln/internal/application/ports"
	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// boxLog records everything the box's log is told, messages and values.
type boxLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *boxLog) record(msg string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(&l.text, msg, fmt.Sprint(kv...))
}

func (l *boxLog) Debug(msg string, kv ...any) { l.record(msg, kv...) }
func (l *boxLog) Info(msg string, kv ...any)  { l.record(msg, kv...) }
func (l *boxLog) Warn(msg string, kv ...any)  { l.record(msg, kv...) }
func (l *boxLog) Error(msg string, kv ...any) { l.record(msg, kv...) }
func (l *boxLog) With(...any) ports.Logger    { return l }
func (l *boxLog) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.text.String() }

// fakeToken stands for a credential in a remote's URL; it is no real token.
const fakeToken = "fake-secret-123"

// wardenSaid is warden's stderr naming a remote whose URL carries one.
var wardenSaid = "fatal: unable to access 'https://x-access-token:" + fakeToken + "@github.com/acme/app.git/': 403\n"

// #200 review B: what warden says goes to the box's log, and a remote URL
// it names never carries its user information there.
func TestWardensWordsReachTheLogWithoutAURLsUserInformation(t *testing.T) {
	for name, run := range map[string]func(*Warden){
		"status publish": func(w *Warden) {
			_ = w.PublishStatus(t.Context(), "/box/clone", "origin", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "")
		},
		"verify": func(w *Warden) { _ = w.Verify(t.Context(), "/repo", sha, trusting) },
	} {
		t.Run(name, func(t *testing.T) {
			f := execx.NewFake().
				On("warden status publish -h", execx.Response{Stderr: statusPublishHelp, ExitCode: 2}).
				On("git remote get-url -- origin", pinnedOrigin).
				On("git remote get-url --push --all -- origin", pinnedOrigin).
				On("warden status publish --commit", execx.Response{Stderr: wardenSaid, ExitCode: 1}).
				On("warden verify --commit", execx.Response{Stderr: wardenSaid, ExitCode: 1})
			w := statusWarden(f)
			log := &boxLog{}
			w.Log = log

			run(w)

			said := log.String()
			if strings.Contains(said, fakeToken) {
				t.Errorf("the box's log holds the URL's credential: %s", said)
			}
			if !strings.Contains(said, "https://REDACTED@github.com/acme/app.git/") {
				t.Errorf("the box's log lost warden's words: %q", said)
			}
		})
	}
}

// warden's words are redacted before they are bounded: a cut through a
// URL's credential would otherwise leave text that no longer reads as a
// URL with user information, and its start would reach the box's log.
func TestWardensWordsAreRedactedBeforeTheyAreCut(t *testing.T) {
	url := "https://x-access-token:" + fakeToken + "@github.com/acme/app.git/"
	// The cut falls four bytes into the token.
	pad := strings.Repeat("a", maxSaid-len(" '")-len("https://x-access-token:")-4)
	f := execx.NewFake().On("warden verify --commit", execx.Response{
		Stdout: pad + " '" + url + "': 403\n", ExitCode: 1,
	})
	w := NewWarden(f, "warden", []string{"KEY1"})
	log := &boxLog{}
	w.Log = log

	_ = w.Verify(t.Context(), "/repo", sha, trusting)

	if said := log.String(); strings.Contains(said, fakeToken[:4]) {
		t.Errorf("the box's log holds the start of the credential: %q", said[len(said)-120:])
	}
}
