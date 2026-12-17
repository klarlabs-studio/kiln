package toolguard

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// machO builds a thin 64-bit Mach-O whose embedded signature's code
// directory has the given version, flags, identifier and team. An empty
// team writes no team offset.
func machO(version, flags uint32, ident, team string) []byte {
	cd := new(bytes.Buffer)
	const cdHeader = 52
	identOff := uint32(cdHeader)
	teamOff := uint32(0)
	if team != "" {
		teamOff = identOff + uint32(len(ident)) + 1
	}
	be := binary.BigEndian
	for _, v := range []uint32{csMagicCodeDirectory, 0, version, flags, 0, identOff, 0, 0, 0} {
		_ = binary.Write(cd, be, v)
	}
	cd.Write([]byte{32, 2, 0, 12}) // hash size, type, platform, page size
	for _, v := range []uint32{0, 0, teamOff} {
		_ = binary.Write(cd, be, v)
	}
	cd.WriteString(ident + "\x00")
	if team != "" {
		cd.WriteString(team + "\x00")
	}
	cdb := cd.Bytes()
	be.PutUint32(cdb[4:], uint32(len(cdb)))

	sb := new(bytes.Buffer)
	for _, v := range []uint32{csMagicEmbeddedSignature, uint32(12 + 8 + len(cdb)), 1, csSlotCodeDirectory, 20} {
		_ = binary.Write(sb, be, v)
	}
	sb.Write(cdb)

	le := binary.LittleEndian
	out := new(bytes.Buffer)
	const header, cmd = 32, 16
	sigOff := uint32(header + cmd)
	for _, v := range []uint32{mhMagic64, cpuArm64, 0, 2, 1, cmd, 0, 0} {
		_ = binary.Write(out, le, v)
	}
	for _, v := range []uint32{lcCodeSignature, cmd, sigOff, uint32(sb.Len())} {
		_ = binary.Write(out, le, v)
	}
	out.Write(sb.Bytes())
	return out.Bytes()
}

// fat wraps thin slices in a universal binary, each at a 4 KiB boundary.
func fat(cpus []uint32, slices ...[]byte) []byte {
	be := binary.BigEndian
	out := new(bytes.Buffer)
	_ = binary.Write(out, be, uint32(fatMagic))
	_ = binary.Write(out, be, uint32(len(slices)))
	off := uint32(4096)
	var offs []uint32
	for i, s := range slices {
		offs = append(offs, off)
		for _, v := range []uint32{cpus[i], 0, off, uint32(len(s)), 12} {
			_ = binary.Write(out, be, v)
		}
		off += (uint32(len(s)) + 4095) &^ 4095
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

// The recorded signer is read from the binary itself, without codesign: a
// Homebrew prefix has hundreds of entries, and codesign takes 7 s for 900.
func TestTheSignerIsReadFromTheEmbeddedSignature(t *testing.T) {
	const ident, team = "com.anthropic.claude-code", "Q6L2SF6YDW"
	host := uint32(cpuArm64)
	if runtime.GOARCH == "amd64" {
		host = cpuAmd64
	}
	other := uint32(cpuAmd64)
	if host == cpuAmd64 {
		other = cpuArm64
	}
	for name, tc := range map[string]struct {
		body []byte
		want Signer
		ok   bool
	}{
		"Developer ID":           {machO(0x20500, csRuntime, ident, team), Signer{Team: team, Identifier: ident}, true},
		"ad-hoc":                 {machO(0x20500, csAdhoc, ident, team), Signer{}, false},
		"linker-signed":          {machO(0x20500, csAdhoc|csLinkerSigned, "a.out", ""), Signer{}, false},
		"no team":                {machO(0x20500, 0, "com.apple.true", ""), Signer{}, false},
		"too old to name a team": {machO(0x20100, 0, ident, team), Signer{}, false},
		"a script":               {[]byte("#!/bin/sh\necho hi\n"), Signer{}, false},
		"empty":                  {nil, Signer{}, false},
		"truncated":              {machO(0x20500, 0, ident, team)[:60], Signer{}, false},
		"universal, host slice": {
			fat([]uint32{other, host}, machO(0x20500, 0, "other.slice", "AAAAAAAAAA"), machO(0x20500, 0, ident, team)),
			Signer{Team: team, Identifier: ident}, true,
		},
		"universal, no host slice": {
			fat([]uint32{0x7}, machO(0x20500, 0, ident, team)), Signer{Team: team, Identifier: ident}, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok := embeddedSigner(writeFile(t, tc.body))
			if ok != tc.ok || got != tc.want {
				t.Errorf("embeddedSigner = %+v, %v; want %+v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
	if _, ok := embeddedSigner(filepath.Join(t.TempDir(), "missing")); ok {
		t.Error("a missing file has a signer")
	}
}

func TestTheRequirementRefusesWhatItCannotQuote(t *testing.T) {
	for _, s := range []Signer{
		{Team: "Q6L2SF6YD", Identifier: "x"},
		{Team: "q6l2sf6ydw", Identifier: "x"},
		{Team: "Q6L2SF6YDW", Identifier: ""},
		{Team: "Q6L2SF6YDW", Identifier: `x" or anchor apple generic and identifier "y`},
		{Team: "Q6L2SF6YDW", Identifier: "x\ny"},
	} {
		if _, err := requirement(s); err == nil {
			t.Errorf("requirement(%+v) = nil error", s)
		}
	}
	req, err := requirement(claudeCode)
	if err != nil {
		t.Fatal(err)
	}
	const want = `anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and ` +
		`certificate leaf[field.1.2.840.113635.100.6.1.13] exists and ` +
		`certificate leaf[subject.OU] = "Q6L2SF6YDW" and identifier "com.anthropic.claude-code"`
	if req != want {
		t.Errorf("requirement =\n%s\nwant\n%s", req, want)
	}
}

// Integration, with the real codesign and a real signed system binary.
// /usr/bin/true carries a valid Apple signature but no Developer ID: the
// requirement is evaluated (codesign exit 3, which a requirement it could
// not parse would not give) and unmet. An unsigned file fails as unsigned.
func TestCodesignChecksARealSignature(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("codesign is macOS's")
	}
	sigs := PlatformSignatures()
	if sigs == nil {
		t.Fatal("no signature check on macOS")
	}
	ctx := t.Context()

	if s, ok := sigs.Signer("/usr/bin/true"); ok {
		t.Errorf("/usr/bin/true names a Developer ID team: %+v", s)
	}
	cd, ok := readCodeDirectory("/usr/bin/true")
	if !ok || cd.ident != "com.apple.true" {
		t.Errorf("code directory of /usr/bin/true = %+v, %v", cd, ok)
	}

	err := sigs.Verify(ctx, "/usr/bin/true", Signer{Team: "Q6L2SF6YDW", Identifier: "com.apple.true"})
	if !errors.Is(err, errRequirementUnmet) {
		t.Errorf("Verify(/usr/bin/true) = %v, want the Developer ID requirement unmet", err)
	}

	script := writeFile(t, []byte("#!/bin/sh\n"))
	if err := sigs.Verify(ctx, script, claudeCode); !errors.Is(err, errUnsigned) {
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
	if s, ok := sigs.Signer(adhoc); ok {
		t.Errorf("an ad-hoc binary names a team: %+v", s)
	}
	if err := sigs.Verify(ctx, adhoc, Signer{Team: "Q6L2SF6YDW", Identifier: "com.apple.true"}); !errors.Is(err, errRequirementUnmet) {
		t.Errorf("Verify(ad-hoc) = %v, want the requirement unmet", err)
	}
}
