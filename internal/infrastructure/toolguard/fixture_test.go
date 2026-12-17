package toolguard

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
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
	// blobs are more embedded blobs, sealed in the slot of their type;
	// unsealed are embedded and not sealed.
	blobs, unsealed map[uint32][]byte
	// cpu and subtype are the header's; zero means this machine's.
	cpu, subtype uint32
	// pageShift is the code directory's page size; zero means 12 (4 KiB).
	pageShift int
}

// hostSubtype is the CPU subtype a plain binary for cpu has: ARM64_ALL,
// X86_64_ALL.
func hostSubtype(cpu uint32) uint32 {
	if cpu == cpuAmd64 {
		return cpuSubtypeX86_64All
	}
	return cpuSubtypeARM64All
}

// build lays the fixture out and returns its bytes and its cdhash.
func (fx binFixture) build() ([]byte, []byte) {
	le, be := binary.LittleEndian, binary.BigEndian
	cpu, subtype := fx.cpu, fx.subtype
	if cpu == 0 {
		cpu = hostCPU()
	}
	if subtype == 0 && fx.cpu == 0 {
		subtype = hostSubtype(cpu)
	}
	shift := fx.pageShift
	if shift == 0 {
		shift = 12
	}
	page := 1 << shift
	const header, lc = 32, 16
	code := new(bytes.Buffer)
	for _, v := range []uint32{mhMagic64, cpu, subtype, 2, 1, lc, 0, 0} {
		_ = binary.Write(code, le, v)
	}
	lcAt := code.Len()
	code.Write(make([]byte, lc)) // filled once the signature's place is known
	code.WriteString(fx.code)
	for code.Len()%16 != 0 {
		code.WriteByte(0)
	}
	codeLimit := code.Len()

	// Every embedded blob, by slot, and which of them are sealed.
	embedded := map[uint32][]byte{}
	sealed := map[uint32]bool{}
	wrap := func(magic uint32, data []byte) []byte {
		b := make([]byte, 8+len(data))
		be.PutUint32(b, magic)
		be.PutUint32(b[4:], uint32(len(b))) //nolint:gosec // fixture
		copy(b[8:], data)
		return b
	}
	if fx.entitlements != nil {
		embedded[csSlotEntitlements], sealed[csSlotEntitlements] = wrap(0xfade7171, fx.entitlements), true
	}
	for slot, data := range fx.blobs {
		embedded[slot], sealed[slot] = wrap(0xfade0c01, data), true
	}
	for slot, data := range fx.unsealed {
		embedded[slot] = wrap(0xfade0c01, data)
	}
	nSpecial := 0
	if fx.plist != nil {
		nSpecial = 1
	}
	for slot := range sealed {
		nSpecial = max(nSpecial, int(slot))
	}
	slots := make([]uint32, 0, len(embedded))
	for slot := range embedded {
		slots = append(slots, slot)
	}
	slices.Sort(slots)

	nCode := (codeLimit + page - 1) / page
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

	count := 1 + len(slots)
	sbHeader := 12 + 8*count
	sbLen := sbHeader + cdLen
	for _, slot := range slots {
		sbLen += len(embedded[slot])
	}
	// The LC_CODE_SIGNATURE is part of the code pages: fill it before
	// hashing them.
	raw := code.Bytes()
	for i, v := range []uint32{lcCodeSignature, lc, uint32(codeLimit), uint32(sbLen)} { //nolint:gosec // fixture
		le.PutUint32(raw[lcAt+4*i:], v)
	}

	cd := make([]byte, cdLen)
	for i, v := range []uint32{csMagicCodeDirectory, uint32(cdLen), csSupportsTeamID, fx.flags, //nolint:gosec // fixture
		uint32(hashOff), uint32(identOff), uint32(nSpecial), uint32(nCode), uint32(codeLimit)} { //nolint:gosec // fixture
		be.PutUint32(cd[4*i:], v)
	}
	cd[36], cd[37], cd[38], cd[39] = 32, hashSHA256, 0, byte(shift)
	be.PutUint32(cd[48:], uint32(teamOff)) //nolint:gosec // fixture
	copy(cd[identOff:], ident)
	copy(cd[identOff+len(ident):], team)
	if fx.plist != nil {
		sum := sha256.Sum256(fx.plist)
		copy(cd[hashOff-1*32:], sum[:])
	}
	for slot := range sealed {
		sum := sha256.Sum256(embedded[slot])
		copy(cd[hashOff-int(slot)*32:], sum[:])
	}
	for i := range nCode {
		end := min((i+1)*page, codeLimit)
		sum := sha256.Sum256(raw[i*page : end])
		copy(cd[hashOff+i*32:], sum[:])
	}

	out := new(bytes.Buffer)
	out.Write(raw)
	for _, v := range []uint32{csMagicEmbeddedSignature, uint32(sbLen), uint32(count), csSlotCodeDirectory, uint32(sbHeader)} { //nolint:gosec // fixture
		_ = binary.Write(out, be, v)
	}
	at := sbHeader + cdLen
	for _, slot := range slots {
		for _, v := range []uint32{slot, uint32(at)} { //nolint:gosec // fixture
			_ = binary.Write(out, be, v)
		}
		at += len(embedded[slot])
	}
	out.Write(cd)
	for _, slot := range slots {
		out.Write(embedded[slot])
	}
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
