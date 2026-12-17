package toolguard

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fat wraps thin slices in a universal binary, each at a 4 KiB boundary.
func fat(cpus []uint32, slices ...[]byte) []byte {
	be := binary.BigEndian
	out := new(bytes.Buffer)
	_ = binary.Write(out, be, uint32(fatMagic))
	_ = binary.Write(out, be, uint32(len(slices))) //nolint:gosec // fixture
	off := uint32(4096)
	var offs []uint32
	for i, s := range slices {
		offs = append(offs, off)
		for _, v := range []uint32{cpus[i], 0, off, uint32(len(s)), 12} { //nolint:gosec // fixture
			_ = binary.Write(out, be, v)
		}
		off += (uint32(len(s)) + 4095) &^ 4095 //nolint:gosec // fixture
	}
	for i, s := range slices {
		out.Write(make([]byte, int(offs[i])-out.Len()))
		out.Write(s)
	}
	return out.Bytes()
}

func writeFile(t *testing.T, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(path, body, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	return path
}

func otherCPU() uint32 {
	if hostCPU() == cpuArm64 {
		return cpuAmd64
	}
	return cpuArm64
}

// The recorded signer is read from the binary itself, without codesign: a
// Homebrew prefix has hundreds of entries, and codesign takes 7 s for 900.
func TestTheSignerIsReadFromTheEmbeddedSignature(t *testing.T) {
	const ident, team = "com.anthropic.claude-code", "Q6L2SF6YDW"
	signed := binFixture{ident: ident, team: team, flags: csRuntime, code: "the program, long enough"}
	thin, _ := signed.build()
	adhoc := signed
	adhoc.flags |= csAdhoc
	linker := signed
	linker.flags = csAdhoc | csLinkerSigned
	noTeam := signed
	noTeam.team = ""
	other := signed
	other.ident, other.team, other.cpu = "other.slice", "AAAAAAAAAA", otherCPU()
	otherThin, _ := other.build()
	for name, tc := range map[string]struct {
		body []byte
		want Signer
		ok   bool
	}{
		"Developer ID":  {thin, Signer{Team: team, Identifier: ident}, true},
		"ad-hoc":        {must(adhoc.build()), Signer{}, false},
		"linker-signed": {must(linker.build()), Signer{}, false},
		"no team":       {must(noTeam.build()), Signer{}, false},
		"a script":      {[]byte("#!/bin/sh\necho hi\n"), Signer{}, false},
		"empty":         {nil, Signer{}, false},
		"truncated":     {thin[:60], Signer{}, false},
		"universal, host slice": {
			fat([]uint32{otherCPU(), hostCPU()}, otherThin, thin), Signer{Team: team, Identifier: ident}, true,
		},
		"universal, no host slice": {fat([]uint32{otherCPU(), 0x7}, otherThin, otherThin), Signer{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := embeddedSigner(t.Context(), writeFile(t, tc.body))
			if ok != tc.ok || !got.sameVendor(tc.want) {
				t.Errorf("embeddedSigner = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
	if _, ok := embeddedSigner(t.Context(), filepath.Join(t.TempDir(), "missing")); ok {
		t.Error("a missing file has a signer")
	}
}

func must(b, _ []byte) []byte { return b }

// inspect checks the bytes it reads against the code directory they carry:
// every code page, and every sealed blob, so a file whose code differs from
// what was signed is never vouched for by its code directory's cdhash.
func TestInspectChecksTheCodeAgainstItsCodeDirectory(t *testing.T) {
	fx := binFixture{ident: "com.anthropic.claude-code", team: "Q6L2SF6YDW", flags: csRuntime,
		code: strings.Repeat("a page and more of code; ", 400), entitlements: []byte("<plist/>")}
	body, cdhash := fx.build()
	id, err := inspectPath(t.Context(), writeFile(t, body))
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(id.cdhashes) != 1 || !bytes.Equal(id.cdhashes[0], cdhash) {
		t.Errorf("cdhashes = %x, want %x", id.cdhashes, cdhash)
	}
	if id.signer.Team != fx.team || id.signer.Identifier != fx.ident || id.flags&csRuntime == 0 ||
		id.arch != archName(hostCPU()) {
		t.Errorf("identity = %+v", id)
	}
	// A universal binary whose only slice is another architecture's (which
	// Rosetta runs) is inspected as that architecture.
	other := fx
	other.cpu = otherCPU()
	otherThin, _ := other.build()
	oid, err := inspectPath(t.Context(), writeFile(t, fat([]uint32{otherCPU()}, otherThin)))
	if err != nil || oid.arch != archName(otherCPU()) {
		t.Errorf("inspect of a one-slice universal binary = %+v, %v; want arch %s", oid, err, archName(otherCPU()))
	}

	for name, at := range map[string]int{
		"the first page":       60,
		"a later page":         5000,
		"the last code byte":   codeEnd(t, body) - 1,
		"the sealed blob":      len(body) - 2,
		"the load command":     40,
		"the header's cputype": 4,
	} {
		t.Run(name, func(t *testing.T) {
			bad := bytes.Clone(body)
			bad[at] ^= 0x01
			if _, err := inspectPath(t.Context(), writeFile(t, bad)); err == nil {
				t.Errorf("a change in %s (byte %d) inspects", name, at)
			}
		})
	}
}

// SHA-1 is broken for this purpose: a binary whose only code directory
// is hashed with it is not vouched for, whatever its pages say.
func TestASHA1CodeDirectoryIsNotTrusted(t *testing.T) {
	fx := binFixture{ident: "com.anthropic.claude-code", team: "Q6L2SF6YDW", flags: csRuntime, code: "the program, long enough"}
	body, _ := fx.build()
	// The code directory follows the super blob's header and one index
	// entry; its hash type is byte 37.
	body[codeEnd(t, body)+12+8+37] = 1
	if id, err := inspectPath(t.Context(), writeFile(t, body)); err == nil {
		t.Errorf("a SHA-1 code directory inspects: %+v", id)
	}
	if d := digest(hashSHA1, []byte("x")); d != nil {
		t.Errorf("the guard hashes with SHA-1: %x", d)
	}
}

// codeEnd is where the signature starts in a fixture.
func codeEnd(t *testing.T, body []byte) int {
	t.Helper()
	return int(binary.LittleEndian.Uint32(body[32+8:]))
}

func TestTheRequirementRefusesWhatItCannotQuote(t *testing.T) {
	pin := []byte("01234567890123456789")
	for _, s := range []Signer{
		{Team: "Q6L2SF6YD", Identifier: "x"},
		{Team: "q6l2sf6ydw", Identifier: "x"},
		{Team: "Q6L2SF6YDW", Identifier: ""},
		{Team: "Q6L2SF6YDW", Identifier: `x" or anchor apple generic and identifier "y`},
		{Team: "Q6L2SF6YDW", Identifier: "x\ny"},
	} {
		if _, err := requirement(s, [][]byte{pin}); err == nil {
			t.Errorf("requirement(%+v) = nil error", s)
		}
	}
	if _, err := requirement(claudeCode, nil); err == nil {
		t.Error("a requirement without a cdhash")
	}
	if _, err := requirement(claudeCode, [][]byte{pin[:19]}); err == nil {
		t.Error("a requirement with a short cdhash")
	}
	req, err := requirement(claudeCode, [][]byte{pin, []byte("abcdefghijabcdefghij")})
	if err != nil {
		t.Fatal(err)
	}
	want := developerIDAnchor + ` and certificate leaf[subject.OU] = "Q6L2SF6YDW"` +
		` and identifier "com.anthropic.claude-code" and notarized` +
		` and (cdhash H"` + hex.EncodeToString(pin) + `" or cdhash H"6162636465666768696a6162636465666768696a")`
	if req != want {
		t.Errorf("requirement =\n%s\nwant\n%s", req, want)
	}
}

func requireCodesign(t *testing.T) Verifier {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("codesign is macOS's")
	}
	v := PlatformVerifier()
	if v == nil {
		t.Fatal("no signature check on macOS")
	}
	return v
}

// Integration, with the real codesign and a real signed system binary.
// /usr/bin/true carries a valid Apple signature but no Developer ID: the
// requirement is evaluated (codesign exit 3, which a requirement it could
// not parse would not give) and unmet. An unsigned file fails as unsigned.
func TestCodesignChecksARealSignature(t *testing.T) {
	v := requireCodesign(t)
	ctx := t.Context()

	if s, ok := embeddedSigner(ctx, "/usr/bin/true"); ok {
		t.Errorf("/usr/bin/true names a Developer ID team: %+v", s)
	}
	id, err := inspectPath(ctx, "/usr/bin/true")
	if err != nil || id.signer.Identifier != "com.apple.true" {
		t.Fatalf("inspect /usr/bin/true = %+v, %v", id, err)
	}
	req, err := requirement(Signer{Team: "Q6L2SF6YDW", Identifier: "com.apple.true"}, id.cdhashes)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(ctx, "/usr/bin/true", id.arch, req); !errors.Is(err, errRequirementUnmet) {
		t.Errorf("Verify(/usr/bin/true) = %v, want the Developer ID requirement unmet", err)
	}

	script := writeFile(t, []byte("#!/bin/sh\n"))
	if err := v.Verify(ctx, script, id.arch, req); !errors.Is(err, errUnsigned) {
		t.Errorf("Verify(unsigned) = %v, want errUnsigned", err)
	}

	// An ad-hoc copy: codesign itself re-signs it without an identity.
	adhoc := filepath.Join(t.TempDir(), "true")
	raw, err := os.ReadFile("/usr/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(adhoc, raw, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, "/usr/bin/codesign", "-f", "-s", "-", adhoc).CombinedOutput(); err != nil {
		t.Fatalf("ad-hoc signing: %v\n%s", err, out)
	}
	if s, ok := embeddedSigner(ctx, adhoc); ok {
		t.Errorf("an ad-hoc binary names a team: %+v", s)
	}
	if err := v.Verify(ctx, adhoc, id.arch, req); !errors.Is(err, errRequirementUnmet) {
		t.Errorf("Verify(ad-hoc) = %v, want the requirement unmet", err)
	}
}

// developerIDBinary finds a small, hardened, Developer ID-signed Mach-O on
// this machine, outside every PATH directory: the apps in /Applications.
// universal asks for a universal binary.
func developerIDBinary(t *testing.T, universal bool) string {
	t.Helper()
	var best string
	var bestSize int64 = 64 << 20
	for _, pattern := range []string{
		"/Applications/*.app/Contents/MacOS/*",
		"/Applications/*.app/Contents/Resources/*",
		"/Applications/*.app/Contents/Resources/bin/*",
	} {
		matches, _ := filepath.Glob(pattern)
		for _, m := range matches {
			info, err := os.Lstat(m)
			if err != nil || !info.Mode().IsRegular() || info.Size() >= bestSize || info.Mode()&0o111 == 0 {
				continue
			}
			if universal && !isUniversal(m) {
				continue
			}
			id, err := inspectPath(t.Context(), m)
			if err != nil || id.signer.Team == "" || id.flags&csRuntime == 0 || id.flags&csAdhoc != 0 {
				continue
			}
			best, bestSize = m, info.Size()
		}
	}
	return best
}

func isUniversal(path string) bool {
	f, err := os.Open(path) //nolint:gosec // a binary in /Applications
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	var head [4]byte
	if _, err := f.ReadAt(head[:], 0); err != nil {
		return false
	}
	m := binary.BigEndian.Uint32(head[:])
	return m == fatMagic || m == fatMagic64
}

// The positive path, with the real codesign: a genuine Developer ID binary
// meets the exact requirement the guard writes, so a typo in it cannot
// make every update refuse with green tests. The same requirement refuses
// another identifier, and a copy with one code byte changed is refused by
// the guard's own check and by codesign.
func TestCodesignAcceptsAGenuineDeveloperIDBinary(t *testing.T) {
	for name, universal := range map[string]bool{"thin or universal": false, "universal": true} {
		t.Run(name, func(t *testing.T) {
			bin := developerIDBinary(t, universal)
			if bin == "" {
				t.Skip("no such hardened Developer ID binary under 64 MB in /Applications")
			}
			acceptsGenuine(t, bin)
		})
	}
}

// acceptsGenuine runs the positive path on one genuine binary. For a
// universal one it is also what shows that codesign is held to the slice
// the guard read: without -a, codesign checks every slice against the one
// slice's cdhash, and refuses.
func acceptsGenuine(t *testing.T, bin string) {
	t.Helper()
	v := requireCodesign(t)
	ctx := t.Context()
	id, err := inspectPath(ctx, bin)
	if err != nil {
		t.Fatal(err)
	}
	req, err := requirement(id.signer, id.cdhashes)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(ctx, bin, id.arch, req); err != nil {
		t.Fatalf("Verify(%s, %s) = %v, want it to pass", bin, req, err)
	}
	t.Logf("%s: %+v", bin, id.signer)

	other := id.signer
	other.Identifier += ".other"
	reqOther, err := requirement(other, id.cdhashes)
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Verify(ctx, bin, id.arch, reqOther); !errors.Is(err, errRequirementUnmet) {
		t.Errorf("Verify(other identifier) = %v, want unmet", err)
	}

	raw, err := os.ReadFile(bin) //nolint:gosec // a binary found above
	if err != nil {
		t.Fatal(err)
	}
	off, _, _, ok := hostSliceOf(bytes.NewReader(raw), int64(len(raw)))
	if !ok {
		t.Fatal("no host slice")
	}
	raw[off+4096+100] ^= 0x01 // in the second page of code
	clone := filepath.Join(t.TempDir(), filepath.Base(bin))
	if err := os.WriteFile(clone, raw, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if _, err := inspectPath(ctx, clone); err == nil {
		t.Error("the guard vouches for a clone with a code byte changed")
	}
	if err := v.Verify(ctx, clone, id.arch, req); err == nil {
		t.Error("codesign passes a clone with a code byte changed")
	}
}
