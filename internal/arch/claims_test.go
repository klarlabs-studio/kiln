package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// The claim rule fixtures: a tiny remote surface each, to prove the checker
// catches what it must before it is trusted to say the real code is clean.
const (
	guarded = `package p
func (s *S) handle() {
	if _, err := s.Deps.CheckClaim(ctx, ev, ref, sha); err != nil { return }
	s.run()
}
func (s *S) run() { s.Engine.Execute(ctx, req) }
`
	unguarded = `package p
func (s *S) handle() { s.run() }
func (s *S) run() { s.Engine.Execute(ctx, req) }
`
	checkedTooLate = `package p
func (s *S) handle() {
	s.run()
	s.Deps.CheckClaim(ctx, ev, ref, sha)
}
func (s *S) run() { s.Engine.Execute(ctx, req) }
`
	// A guard one call away: admit calls CheckClaim, handle calls admit
	// before it builds, the shape of kilnd's webhook path.
	guardedThroughAHelper = `package p
func (s *S) handle() {
	if err := s.admit(); err != nil { return }
	go s.run()
}
func (s *S) admit() error { _, err := s.Deps.CheckClaim(ctx, ev, ref, sha); return err }
func (s *S) run() { s.Engine.Execute(ctx, req) }
`
	// A handler registered as a method value, not called: still an entry.
	registeredUnguarded = `package p
func (s *S) routes() { mux.HandleFunc("/run", s.handle) }
func (s *S) handle() { s.Engine.RunScheduled(ctx, req) }
`
	// The engine reached from a closure inside a guarded function.
	guardedClosure = `package p
func (f *F) Run() {
	f.d.CheckClaim(ctx, ev, ref, sha)
	withLock(func() error { _, err := f.d.Engine.Execute(ctx, req); return err })
}
`
)

func parseSrc(t *testing.T, src string) []*ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "fixture.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	return []*ast.File{f}
}

func TestTheClaimCheckerCatchesAnUncheckedPath(t *testing.T) {
	for name, tc := range map[string]struct {
		src  string
		want bool
	}{
		"guarded":                  {guarded, false},
		"unguarded":                {unguarded, true},
		"checked too late":         {checkedTooLate, true},
		"guarded through a helper": {guardedThroughAHelper, false},
		"registered, unguarded":    {registeredUnguarded, true},
		"guarded closure":          {guardedClosure, false},
	} {
		got := claimViolations(parseSrc(t, tc.src))
		if (len(got) > 0) != tc.want {
			t.Errorf("%s: violations %q, want violation=%v", name, got, tc.want)
		}
	}
}

// remoteSurfaces are the files where somebody other than the operator at
// the box asks for a build: kilnd's HTTP routes and the MCP server. Each
// path from them to the engine passes boot.CheckClaim first (#130, #143,
// #147; split 5 of #66).
var remoteSurfaces = []string{
	"interfaces/daemon/daemon.go",
	"interfaces/daemon/eventclaim.go",
	"interfaces/cli/mcp.go",
}

// localSurfaces reach the engine on the operator's own say-so. Each needs a
// reason, so a new surface cannot slip in as "local" by default.
var localSurfaces = map[string]string{
	"interfaces/cli/run.go": "kiln run: the operator at the box names the commit and event",
}

func TestEveryRemoteSurfaceChecksTheClaimBeforeTheEngine(t *testing.T) {
	root := ".."
	var files []*ast.File
	for _, rel := range remoteSurfaces {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, rel), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	// One package at a time: daemon's files together, mcp.go alone.
	byDir := map[string][]*ast.File{}
	for i, rel := range remoteSurfaces {
		byDir[filepath.Dir(rel)] = append(byDir[filepath.Dir(rel)], files[i])
	}
	for dir, pkg := range byDir {
		if v := claimViolations(pkg); len(v) > 0 {
			t.Errorf("%s reaches the engine without boot.CheckClaim:\n  %s", dir, strings.Join(v, "\n  "))
		}
	}
}

// Every file under interfaces/ that calls the engine is classified, so a new
// remote surface is checked from its first line rather than discovered later.
func TestEveryEngineCallerIsClassified(t *testing.T) {
	for rel := range engineCallers(t, filepath.Join("..", "interfaces")) {
		rel = filepath.ToSlash(filepath.Join("interfaces", rel))
		if _, local := localSurfaces[rel]; local {
			continue
		}
		known := false
		for _, r := range remoteSurfaces {
			known = known || r == rel
		}
		if !known {
			t.Errorf("%s calls the engine but is in neither remoteSurfaces nor localSurfaces", rel)
		}
	}
}
