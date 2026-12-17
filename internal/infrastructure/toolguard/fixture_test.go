package toolguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// binFixture describes a signed Mach-O in the format codesign writes: a
// thin 64-bit header, LC_CODE_SIGNATURE, code, and a super blob holding a
// SHA-256 code directory whose code slots hash the file's own pages. The
// guard reads such a file with its real parser; only codesign is faked.
type binFixture struct {
	ident, team string
	flags       uint32
	code        string
	// plist, when set, is sealed in special slot -1, as a bundle's
	// Contents/Info.plist is.
	plist []byte
	// entitlements, when set, are embedded and sealed in slot -5.
	entitlements []byte
	// cpu is the header's CPU type; zero means this machine's.
	cpu uint32
}

const fixturePage = 1 << 12

// build lays the fixture out and returns its bytes and its cdhash.
func (fx binFixture) build() ([]byte, []byte) {
	le, be := binary.LittleEndian, binary.BigEndian
	cpu := fx.cpu
	if cpu == 0 {
		cpu = hostCPU()
	}
	const header, lc = 32, 16
	code := new(bytes.Buffer)
	for _, v := range []uint32{mhMagic64, cpu, 0, 2, 1, lc, 0, 0} {
		_ = binary.Write(code, le, v)
	}
	lcAt := code.Len()
	code.Write(make([]byte, lc)) // filled once the signature's place is known
	code.WriteString(fx.code)
	for code.Len()%16 != 0 {
		code.WriteByte(0)
	}
	codeLimit := code.Len()

	nSpecial := 0
	if fx.plist != nil {
		nSpecial = 1
	}
	if fx.entitlements != nil {
		nSpecial = 5
	}
	nCode := (codeLimit + fixturePage - 1) / fixturePage
	const cdHeader = 52
	ident := []byte(fx.ident + "\x00")
	team := []byte{}
	if fx.team != "" {
		team = []byte(fx.team + "\x00")
	}
	identOff := cdHeader
	teamOff := 0
	if fx.team != "" {
		teamOff = identOff + len(ident)
	}
	hashOff := cdHeader + len(ident) + len(team) + nSpecial*32
	cdLen := hashOff + nCode*32

	// The LC_CODE_SIGNATURE is part of the code pages: fill it before
	// hashing them.
	var entBlob []byte
	if fx.entitlements != nil {
		entBlob = make([]byte, 8+len(fx.entitlements))
		be.PutUint32(entBlob, 0xfade7171)
		be.PutUint32(entBlob[4:], uint32(len(entBlob))) //nolint:gosec // fixture
		copy(entBlob[8:], fx.entitlements)
	}
	count := 1
	if entBlob != nil {
		count = 2
	}
	sbHeader := 12 + 8*count
	sbLen := sbHeader + cdLen + len(entBlob)
	raw := code.Bytes()
	for i, v := range []uint32{lcCodeSignature, lc, uint32(codeLimit), uint32(sbLen)} { //nolint:gosec // fixture
		le.PutUint32(raw[lcAt+4*i:], v)
	}

	cd := make([]byte, cdLen)
	for i, v := range []uint32{csMagicCodeDirectory, uint32(cdLen), csSupportsTeamID, fx.flags, //nolint:gosec // fixture
		uint32(hashOff), uint32(identOff), uint32(nSpecial), uint32(nCode), uint32(codeLimit)} { //nolint:gosec // fixture
		be.PutUint32(cd[4*i:], v)
	}
	cd[36], cd[37], cd[38], cd[39] = 32, hashSHA256, 0, 12
	be.PutUint32(cd[48:], uint32(teamOff)) //nolint:gosec // fixture
	copy(cd[identOff:], ident)
	copy(cd[identOff+len(ident):], team)
	if fx.plist != nil {
		sum := sha256.Sum256(fx.plist)
		copy(cd[hashOff-1*32:], sum[:])
	}
	if entBlob != nil {
		sum := sha256.Sum256(entBlob)
		copy(cd[hashOff-5*32:], sum[:])
	}
	for i := range nCode {
		end := min((i+1)*fixturePage, codeLimit)
		sum := sha256.Sum256(raw[i*fixturePage : end])
		copy(cd[hashOff+i*32:], sum[:])
	}

	out := new(bytes.Buffer)
	out.Write(raw)
	for _, v := range []uint32{csMagicEmbeddedSignature, uint32(sbLen), uint32(count), csSlotCodeDirectory, uint32(sbHeader)} { //nolint:gosec // fixture
		_ = binary.Write(out, be, v)
	}
	if entBlob != nil {
		for _, v := range []uint32{csSlotEntitlements, uint32(sbHeader + cdLen)} { //nolint:gosec // fixture
			_ = binary.Write(out, be, v)
		}
	}
	out.Write(cd)
	out.Write(entBlob)
	sum := sha256.Sum256(cd)
	return out.Bytes(), sum[:20]
}

// put writes the fixture at path, replacing whatever is there with a new
// file, and returns its cdhash.
func (fx binFixture) put(t *testing.T, path string) []byte {
	t.Helper()
	body, cdhash := fx.build()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	return cdhash
}

// plistVersion is a bundle's Info.plist naming a version.
func plistVersion(v string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleIdentifier</key>
	<string>com.anthropic.claude-code</string>
	<key>CFBundleShortVersionString</key>
	<string>` + v + `</string>
</dict>
</plist>
`)
}

// flipCode changes one byte of the code in the file at path, in place,
// leaving its code directory as it was: the clone the review built.
func flipCode(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path) //nolint:gosec // test fixture
	if err != nil {
		t.Fatal(err)
	}
	raw[60] ^= 0xff // inside the code, after the header and load command
	tmp := path + ".clone"
	if err := os.WriteFile(tmp, raw, 0o700); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}
