package toolguard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.klarlabs.de/kiln/internal/infrastructure/execx"
)

// Signer is who signed a binary: the Developer ID team Apple issued the
// signing certificate to, and the signing identifier the vendor gave it
// (com.anthropic.claude-code). A vendor's update keeps both (#224).
type Signer struct {
	Team       string `json:"team"`
	Identifier string `json:"identifier"`
	// Bundle marks an app bundle's main executable, whose Contents/Info.plist
	// the signature seals.
	Bundle bool `json:"bundle,omitempty"`
	// Version is a bundle's CFBundleShortVersionString, when its Info.plist
	// is the one the signature seals. Empty for a bare Mach-O.
	Version string `json:"version,omitempty"`
}

func (s Signer) sameVendor(o Signer) bool { return s.Team == o.Team && s.Identifier == o.Identifier }

// Verifier is the platform's code-signing check (#224).
type Verifier interface {
	// Verify checks the code at path, the slice for arch (arm64, x86_64)
	// of a universal binary, against a code requirement, strictly and with
	// an online notarization check. Nil means it met it.
	Verify(ctx context.Context, path, arch, requirement string) error
}

var (
	// errRequirementUnmet: a valid signature that does not meet the
	// requirement (ad hoc, Apple's own, another vendor's, another code
	// directory, not notarized).
	errRequirementUnmet = errors.New("does not meet the vendor-update requirement")
	// errUnsigned: codesign found no signature at all.
	errUnsigned = errors.New("not signed")
	// errNotSigned: the guard's own parser found no embedded signature in a
	// Mach-O for this machine.
	errNotSigned = errors.New("no embedded code signature for this machine")
	// errSlices: a universal binary with more than one slice of this
	// machine's CPU type, of which the kernel picks its own.
	errSlices = errors.New("more than one slice of this machine's CPU type (arm64 and arm64e, or x86_64 and x86_64h)")
	// errCode: the bytes read do not match the code directory they carry.
	errCode = errors.New("code does not match its code directory")
)

// PlatformVerifier is the code-signing check of this platform: codesign on
// macOS, from /usr/bin and never from PATH, whose user-writable
// directories are what the guard watches. Nil elsewhere, which keeps every
// change a change.
func PlatformVerifier() Verifier {
	if runtime.GOOS != "darwin" {
		return nil
	}
	const codesign = "/usr/bin/codesign"
	if _, err := os.Stat(codesign); err != nil {
		return nil
	}
	return &Codesign{Path: codesign, Run: execx.NewSystem()}
}

// Codesign checks signatures with Apple's codesign.
type Codesign struct {
	// Path is codesign's absolute path.
	Path string
	Run  execx.Runner
}

// verifyTimeout bounds one check: codesign hashes the whole binary (about
// a second for Claude Code's 200 MB) and asks Apple for its notarization.
const verifyTimeout = 2 * time.Minute

// Verify implements Verifier.
func (c *Codesign) Verify(ctx context.Context, path, arch, req string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("toolguard: codesign: %q is not an absolute path", path)
	}
	if arch == "" {
		return fmt.Errorf("toolguard: codesign: no architecture for %s", path)
	}
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	res, err := c.Run.Run(ctx, execx.Cmd{
		Name: c.Path, Dir: "/",
		// -a: codesign checks the slice the guard read, and only it. Without
		// it, every slice of a universal binary is held to the requirement,
		// whose cdhashes are that one slice's.
		Args: []string{"--verify", "--strict", "--check-notarization", "-a", arch, "-R=" + req, path},
	})
	if err == nil {
		return nil
	}
	code, exited := execx.ExitCode(err)
	switch {
	case exited && code == 3: // the requirement was evaluated and failed
		return fmt.Errorf("%w: %s", errRequirementUnmet, path)
	case exited && strings.Contains(res.Stderr, "not signed at all"):
		return fmt.Errorf("%w: %s", errUnsigned, path)
	default:
		return fmt.Errorf("toolguard: codesign %s: %w", path, err)
	}
}

var (
	teamID     = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,254}$`)
)

// ParseVendorTeams reads the operator's list of Developer ID teams whose
// updates the guard may accept (KILN_TOOLGUARD_VENDOR_TEAMS, `kiln box
// install --trust-vendor-team`): team IDs separated by commas or spaces.
func ParseVendorTeams(s string) ([]string, error) {
	var out []string
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		if !teamID.MatchString(f) {
			return nil, fmt.Errorf("toolguard: %q is not a Developer ID team ID (ten capital letters or digits)", f)
		}
		out = append(out, f)
	}
	return out, nil
}

// developerIDAnchor is Apple's anchor, a Developer ID intermediate and a
// Developer ID Application leaf: a certificate Apple issued, not one that
// only names a team in its OU.
const developerIDAnchor = `anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and ` +
	`certificate leaf[field.1.2.840.113635.100.6.1.13] exists`

// requirement is the code requirement a vendor update must meet: the
// Developer ID anchor, the recorded team in the leaf, the recorded
// identifier, notarization, and one of the cdhashes of the code directories
// the guard read and checked the file against. The cdhash pins codesign to
// that code: what it reads under the path, which the box user can swap
// while it runs, must carry the same code directory. The team and
// identifier come from a file the box user could have written, so
// anything that cannot be quoted safely is refused rather than escaped.
func requirement(s Signer, cdhashes [][]byte) (string, error) {
	if !teamID.MatchString(s.Team) || !identifier.MatchString(s.Identifier) {
		return "", fmt.Errorf("toolguard: not a Developer ID team and identifier: %q, %q", s.Team, s.Identifier)
	}
	if len(cdhashes) == 0 {
		return "", errors.New("toolguard: no cdhash to pin the requirement to")
	}
	pins := make([]string, 0, len(cdhashes))
	for _, h := range cdhashes {
		if len(h) != cdhashLen {
			return "", fmt.Errorf("toolguard: a cdhash of %d bytes", len(h))
		}
		pins = append(pins, `cdhash H"`+hex.EncodeToString(h)+`"`)
	}
	return developerIDAnchor + ` and certificate leaf[subject.OU] = "` + s.Team + `"` +
		` and identifier "` + s.Identifier + `" and notarized` +
		` and (` + strings.Join(pins, " or ") + `)`, nil
}

// Mach-O and code-signing constants (<mach-o/loader.h>, <mach-o/fat.h>,
// <Kernel/kern/cs_blobs.h>).
const (
	mhMagic                    = 0xfeedface
	mhMagic64                  = 0xfeedfacf
	fatMagic                   = 0xcafebabe
	fatMagic64                 = 0xcafebabf
	cpuArm64                   = 0x0100000c
	cpuAmd64                   = 0x01000007
	cpuSubtypeMask             = 0xff000000 // capability bits, such as arm64e's pointer-auth ABI
	cpuSubtypeARM64All         = 0
	cpuSubtypeARM64E           = 2
	cpuSubtypeX86_64All        = 3
	cpuSubtypeX86_64H          = 8
	lcCodeSignature            = 0x1d
	csMagicEmbeddedSignature   = 0xfade0cc0
	csMagicCodeDirectory       = 0xfade0c02
	csSlotCodeDirectory        = 0
	csSlotInfoPlist            = 1
	csSlotRequirements         = 2
	csSlotEntitlements         = 5
	csSlotEntitlementsDER      = 7
	csSlotLaunchConstraintSelf = 8
	csSlotLibraryConstraint    = 11
	csSlotAlternateCD          = 0x1000
	csAlternateCDs             = 5
	csAdhoc                    = 0x2
	csRuntime                  = 0x10000
	csLinkerSigned             = 0x20000
	csSupportsScatter          = 0x20100
	csSupportsTeamID           = 0x20200
	csSupportsCodeLimit64      = 0x20300
	hashSHA1                   = 1
	hashSHA256                 = 2
	hashSHA256Truncated        = 3
	hashSHA384                 = 4
	cdhashLen                  = 20
)

// Bounds on what is read from a file the box user could have written.
const (
	maxFatArches   = 32
	maxLoadCmds    = 1 << 20
	maxSignature   = 64 << 20
	maxSignerField = 256
	maxBlobs       = 64
	maxPlist       = 1 << 20
	minPageShift   = 12
	maxPageShift   = 16
)

// identity is what the guard read from a binary: who its code directories
// name, their flags, and their cdhashes.
type identity struct {
	signer   Signer
	flags    uint32
	cdhashes [][]byte
	// arch is the architecture of the slice read, as codesign names it.
	arch string
}

// hostCPU is the Mach-O CPU type this machine executes.
func hostCPU() uint32 {
	switch runtime.GOARCH {
	case "arm64":
		return cpuArm64
	case "amd64":
		return cpuAmd64
	}
	return 0
}

// archName is codesign's name for a Mach-O CPU type and subtype, exact:
// arm64e is not arm64, x86_64h is not x86_64. Empty for one the guard does
// not check.
func archName(cpu, subtype uint32) string {
	switch [2]uint32{cpu, subtype &^ cpuSubtypeMask} {
	case [2]uint32{cpuArm64, cpuSubtypeARM64All}:
		return "arm64"
	case [2]uint32{cpuArm64, cpuSubtypeARM64E}:
		return "arm64e"
	case [2]uint32{cpuAmd64, cpuSubtypeX86_64All}:
		return "x86_64"
	case [2]uint32{cpuAmd64, cpuSubtypeX86_64H}:
		return "x86_64h"
	}
	return ""
}

// embeddedSigner is the Developer ID signer the binary's embedded
// signature names, for the record: read without hashing its pages, which
// for every entry of a Homebrew prefix would cost seconds. The guard
// checks the code of a binary only when it replaced a recorded one.
func embeddedSigner(ctx context.Context, path string) (Signer, bool) {
	f, st, err := openBinary(path)
	if err != nil {
		return Signer{}, false
	}
	defer func() { _ = f.Close() }()
	id, err := inspect(ctx, f, path, st.Size, false)
	if err != nil || id.flags&(csAdhoc|csLinkerSigned) != 0 || id.signer.Team == "" || id.signer.Identifier == "" {
		return Signer{}, false
	}
	return id.signer, true
}

// inspectPath opens path without blocking and inspects it, its pages
// checked.
func inspectPath(ctx context.Context, path string) (identity, error) {
	f, st, err := openBinary(path)
	if err != nil {
		return identity{}, err
	}
	defer func() { _ = f.Close() }()
	return inspect(ctx, f, path, st.Size, true)
}

// inspect reads the code directories of the slice of r this machine runs.
// With pages, every code page and every embedded sealed blob is checked
// against each code directory, so a cdhash it returns vouches for the
// bytes read, not only for the code directory. path places an app bundle's
// Info.plist, whose sealed version it reads.
func inspect(ctx context.Context, r io.ReaderAt, path string, size int64, pages bool) (identity, error) {
	off, sliceSize, cpu, subtype, err := hostSliceOf(r, size)
	if err != nil {
		return identity{}, err
	}
	if archName(cpu, subtype) == "" {
		return identity{}, errNotSigned
	}
	sig, ok := signatureOf(r, off, sliceSize)
	if !ok {
		return identity{}, errNotSigned
	}
	cds, blobs, err := superBlob(sig)
	if err != nil {
		return identity{}, err
	}
	if cds = strongCDs(cds); len(cds) == 0 {
		return identity{}, fmt.Errorf("%w: only SHA-1 code directories", errCode)
	}
	id := identity{arch: archName(cpu, subtype)}
	for i, raw := range cds {
		cd, err := parseCodeDirectory(raw)
		if err != nil {
			return identity{}, err
		}
		if i == 0 {
			id.signer = Signer{Team: cd.team, Identifier: cd.ident}
			id.flags = cd.flags
		} else if cd.team != id.signer.Team || cd.ident != id.signer.Identifier || cd.flags != id.flags {
			return identity{}, fmt.Errorf("%w: its code directories disagree", errCode)
		}
		id.cdhashes = append(id.cdhashes, digest(cd.hashType, raw)[:cdhashLen])
		if err := cd.checkSealedBlobs(blobs); err != nil {
			return identity{}, err
		}
		if pages {
			if err := cd.checkPages(ctx, r, off, sliceSize); err != nil {
				return identity{}, err
			}
		}
	}
	id.signer.Bundle, id.signer.Version = bundleVersion(path, cds)
	return id, nil
}

// hostSliceOf is the offset, size, CPU type and subtype of the thin Mach-O
// in r this machine runs: r itself, the one slice of its CPU type in a
// universal binary, or the only slice of one (which Rosetta runs).
//
// A universal binary with more than one slice of this machine's CPU type
// is refused (#226 review). The kernel grades them, preferring arm64e over
// arm64 on Apple silicon and x86_64h over x86_64 on Intel, and codesign -a
// picks its own best match. With two candidates the slice the guard and
// codesign check need not be the one that runs; with one, it must be.
func hostSliceOf(r io.ReaderAt, size int64) (off, sliceSize int64, cpu, subtype uint32, err error) {
	var head [12]byte
	if _, err := r.ReadAt(head[:], 0); err != nil {
		return 0, 0, 0, 0, errNotSigned
	}
	magic := binary.BigEndian.Uint32(head[:4])
	if magic != fatMagic && magic != fatMagic64 {
		// A thin Mach-O: its CPU type and subtype follow the magic, in its
		// byte order.
		return 0, size, binary.LittleEndian.Uint32(head[4:]), binary.LittleEndian.Uint32(head[8:]), nil
	}
	n := binary.BigEndian.Uint32(head[4:])
	if n == 0 || n > maxFatArches {
		return 0, 0, 0, 0, errNotSigned // a Java class file shares the magic
	}
	archSize := int64(20)
	if magic == fatMagic64 {
		archSize = 32
	}
	type slice struct {
		off, size    int64
		cpu, subtype uint32
	}
	var host []slice
	var last slice
	for i := range int64(n) {
		arch := make([]byte, archSize)
		if _, err := r.ReadAt(arch, 8+i*archSize); err != nil {
			return 0, 0, 0, 0, errNotSigned
		}
		var o, s uint64
		if magic == fatMagic64 {
			o, s = binary.BigEndian.Uint64(arch[8:]), binary.BigEndian.Uint64(arch[16:])
		} else {
			o, s = uint64(binary.BigEndian.Uint32(arch[8:])), uint64(binary.BigEndian.Uint32(arch[12:]))
		}
		if o > uint64(size) || s > uint64(size)-o { //nolint:gosec // size is a file's, not negative
			return 0, 0, 0, 0, errNotSigned
		}
		last = slice{int64(o), int64(s), binary.BigEndian.Uint32(arch[:4]), binary.BigEndian.Uint32(arch[4:])} //nolint:gosec // bounded by size above
		if last.cpu == hostCPU() {
			host = append(host, last)
		}
	}
	switch {
	case len(host) == 1:
		return host[0].off, host[0].size, host[0].cpu, host[0].subtype, nil
	case len(host) > 1:
		return 0, 0, 0, 0, errSlices
	case n == 1:
		return last.off, last.size, last.cpu, last.subtype, nil
	default:
		return 0, 0, 0, 0, errNotSigned
	}
}

// signatureOf reads the embedded signature of the thin Mach-O at off.
func signatureOf(r io.ReaderAt, off, sliceSize int64) ([]byte, bool) {
	var head [28]byte
	if sliceSize < int64(len(head)) {
		return nil, false
	}
	if _, err := r.ReadAt(head[:], off); err != nil {
		return nil, false
	}
	le := binary.LittleEndian
	var hsize int64
	switch le.Uint32(head[:4]) {
	case mhMagic:
		hsize = 28
	case mhMagic64:
		hsize = 32
	default:
		return nil, false
	}
	ncmds, sizeofcmds := le.Uint32(head[16:]), le.Uint32(head[20:])
	if sizeofcmds > maxLoadCmds || hsize+int64(sizeofcmds) > sliceSize {
		return nil, false
	}
	cmds := make([]byte, sizeofcmds)
	if _, err := r.ReadAt(cmds, off+hsize); err != nil {
		return nil, false
	}
	for range ncmds {
		if len(cmds) < 8 {
			return nil, false
		}
		cmd, cmdsize := le.Uint32(cmds), le.Uint32(cmds[4:])
		if cmdsize < 8 || int64(cmdsize) > int64(len(cmds)) {
			return nil, false
		}
		if cmd == lcCodeSignature && cmdsize >= 16 {
			dataoff, datasize := int64(le.Uint32(cmds[8:])), int64(le.Uint32(cmds[12:]))
			if datasize > maxSignature || dataoff+datasize > sliceSize {
				return nil, false
			}
			sig := make([]byte, datasize)
			if _, err := r.ReadAt(sig, off+dataoff); err != nil {
				return nil, false
			}
			return sig, true
		}
		cmds = cmds[cmdsize:]
	}
	return nil, false
}

// superBlob splits an embedded signature into its code directories (the
// primary and the alternates) and its other blobs, by slot type.
func superBlob(sig []byte) (cds [][]byte, blobs map[uint32][]byte, err error) {
	be := binary.BigEndian
	if len(sig) < 12 || be.Uint32(sig) != csMagicEmbeddedSignature {
		return nil, nil, errNotSigned
	}
	length, count := be.Uint32(sig[4:]), be.Uint32(sig[8:])
	if int64(length) > int64(len(sig)) || count > maxBlobs || 12+8*int64(count) > int64(length) {
		return nil, nil, fmt.Errorf("%w: a malformed super blob", errCode)
	}
	sig = sig[:length]
	blobs = map[uint32][]byte{}
	for i := range count {
		at := 12 + 8*i
		typ, off := be.Uint32(sig[at:]), be.Uint32(sig[at+4:])
		if int64(off)+8 > int64(len(sig)) {
			return nil, nil, fmt.Errorf("%w: a blob outside the signature", errCode)
		}
		blen := be.Uint32(sig[off+4:])
		if blen < 8 || int64(off)+int64(blen) > int64(len(sig)) {
			return nil, nil, fmt.Errorf("%w: a blob outside the signature", errCode)
		}
		blob := sig[off : off+blen]
		if _, dup := blobs[typ]; dup {
			return nil, nil, fmt.Errorf("%w: slot %#x twice", errCode, typ)
		}
		blobs[typ] = blob
		if typ == csSlotCodeDirectory || (typ >= csSlotAlternateCD && typ < csSlotAlternateCD+csAlternateCDs) {
			cds = append(cds, blob)
		}
	}
	if len(cds) == 0 {
		return nil, nil, errNotSigned
	}
	return cds, blobs, nil
}

// strongCDs are the code directories not hashed with SHA-1, which is
// broken for this purpose. A binary signed for older macOS carries a SHA-1
// primary beside a SHA-256 alternate; the kernel validates with the
// strongest, codesign reports its cdhash, and so does the guard.
func strongCDs(cds [][]byte) [][]byte {
	var out [][]byte
	for _, raw := range cds {
		if len(raw) > 37 && raw[37] != hashSHA1 {
			out = append(out, raw)
		}
	}
	return out
}

// codeDirectory is what the guard reads from one code directory.
type codeDirectory struct {
	raw                []byte
	flags              uint32
	ident, team        string
	hashOffset         uint64
	nSpecial, nCode    uint64
	codeLimit          uint64
	hashSize, hashType int
	pageShift          int
}

func parseCodeDirectory(raw []byte) (codeDirectory, error) {
	be := binary.BigEndian
	bad := func(what string) (codeDirectory, error) {
		return codeDirectory{}, fmt.Errorf("%w: code directory: %s", errCode, what)
	}
	if len(raw) < 44 || be.Uint32(raw) != csMagicCodeDirectory {
		return bad("too short")
	}
	version := be.Uint32(raw[8:])
	cd := codeDirectory{
		raw: raw, flags: be.Uint32(raw[12:]),
		hashOffset: uint64(be.Uint32(raw[16:])),
		nSpecial:   uint64(be.Uint32(raw[24:])), nCode: uint64(be.Uint32(raw[28:])),
		codeLimit: uint64(be.Uint32(raw[32:])),
		hashSize:  int(raw[36]), hashType: int(raw[37]), pageShift: int(raw[39]),
	}
	var ok bool
	if cd.ident, ok = cstring(raw, be.Uint32(raw[20:])); !ok {
		return bad("identifier")
	}
	if version >= csSupportsScatter && len(raw) >= 48 && be.Uint32(raw[44:]) != 0 {
		return bad("scatter vectors are not supported")
	}
	if version >= csSupportsTeamID && len(raw) >= 52 {
		if off := be.Uint32(raw[48:]); off != 0 {
			if cd.team, ok = cstring(raw, off); !ok {
				return bad("team")
			}
		}
	}
	if version >= csSupportsCodeLimit64 && len(raw) >= 64 {
		if limit64 := be.Uint64(raw[56:]); limit64 != 0 {
			cd.codeLimit = limit64
		}
	}
	if size := len(digest(cd.hashType, nil)); size == 0 || cd.hashSize == 0 || cd.hashSize > size {
		return bad("hash type")
	}
	hs := uint64(cd.hashSize)
	if cd.hashOffset < cd.nSpecial*hs || cd.hashOffset+cd.nCode*hs > uint64(len(raw)) {
		return bad("hash slots outside the code directory")
	}
	// codesign writes 4 KiB (12) to 64 KiB (16) pages. 0 would be one page
	// of the whole code, and anything larger a buffer of the file's choice.
	if cd.pageShift < minPageShift || cd.pageShift > maxPageShift {
		return bad(fmt.Sprintf("page size 2^%d is not one codesign writes", cd.pageShift))
	}
	return cd, nil
}

// slot is the hash in the code directory for slot n: code pages from 0,
// special slots from -1 down.
func (cd codeDirectory) slot(n int64) []byte {
	at := int64(cd.hashOffset) + n*int64(cd.hashSize) //nolint:gosec // bounded in parseCodeDirectory
	return cd.raw[at : at+int64(cd.hashSize)]
}

// sealed reports what the code directory seals in special slot n: the hash,
// or nil when it has no such slot or seals nothing there.
func (cd codeDirectory) sealed(n uint32) []byte {
	if uint64(n) > cd.nSpecial {
		return nil
	}
	h := cd.slot(-int64(n))
	if bytes.Count(h, []byte{0}) == len(h) {
		return nil
	}
	return h
}

// checkSealedBlobs checks the blobs embedded beside the code directory
// that it seals: requirements, entitlements, and launch and library
// constraints (slots 8 to 11). A blob that is there and not sealed, or
// sealed and not there, does not match.
func (cd codeDirectory) checkSealedBlobs(blobs map[uint32][]byte) error {
	slots := []uint32{csSlotRequirements, csSlotEntitlements, csSlotEntitlementsDER}
	for n := uint32(csSlotLaunchConstraintSelf); n <= csSlotLibraryConstraint; n++ {
		slots = append(slots, n)
	}
	for _, n := range slots {
		blob, there := blobs[n]
		want := cd.sealed(n)
		switch {
		case there && want == nil:
			return fmt.Errorf("%w: slot %d is not sealed", errCode, n)
		case !there && want != nil:
			return fmt.Errorf("%w: slot %d is sealed but missing", errCode, n)
		case there && !bytes.Equal(digest(cd.hashType, blob)[:cd.hashSize], want):
			return fmt.Errorf("%w: slot %d", errCode, n)
		}
	}
	return nil
}

// checkPages hashes each code page of the slice at off and compares it
// with its code slot.
func (cd codeDirectory) checkPages(ctx context.Context, r io.ReaderAt, off, sliceSize int64) error {
	if cd.codeLimit > uint64(sliceSize) { //nolint:gosec // a file size
		return fmt.Errorf("%w: code limit beyond the binary", errCode)
	}
	page := uint64(1) << cd.pageShift // 4 to 64 KiB: parseCodeDirectory
	want := (cd.codeLimit + page - 1) / page
	if cd.nCode != want {
		return fmt.Errorf("%w: %d code slots for %d pages", errCode, cd.nCode, want)
	}
	buf := make([]byte, page)
	for i := range cd.nCode {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := i * page
		n := min(page, cd.codeLimit-start)
		if _, err := r.ReadAt(buf[:n], off+int64(start)); err != nil { //nolint:gosec // bounded by codeLimit
			return fmt.Errorf("%w: %w", errCode, err)
		}
		if !bytes.Equal(digest(cd.hashType, buf[:n])[:cd.hashSize], cd.slot(int64(i))) { //nolint:gosec // i < nCode
			return fmt.Errorf("%w: page %d", errCode, i)
		}
	}
	return nil
}

// digest hashes b as a code directory's hash type does; nil for a type
// the guard does not trust. SHA-1 is not trusted: a SHA-1 code directory
// is skipped (strongCDs), as the kernel prefers a stronger one.
func digest(hashType int, b []byte) []byte {
	switch hashType {
	case hashSHA256, hashSHA256Truncated:
		s := sha256.Sum256(b)
		return s[:]
	case hashSHA384:
		s := sha512.Sum384(b)
		return s[:]
	}
	return nil
}

// cstring is the NUL-terminated string at off in b.
func cstring(b []byte, off uint32) (string, bool) {
	if off == 0 || int64(off) >= int64(len(b)) {
		return "", false
	}
	rest := b[off:]
	if len(rest) > maxSignerField {
		rest = rest[:maxSignerField]
	}
	end := bytes.IndexByte(rest, 0)
	if end <= 0 {
		return "", false
	}
	return string(rest[:end]), true
}

// bundleVersion reports whether path is an app bundle's main executable
// (<name>.app/Contents/MacOS/<exe>) and, if every code directory seals the
// Info.plist that is there now, the CFBundleShortVersionString it names.
// The plist is read once and parsed from the bytes that were hashed.
func bundleVersion(path string, cds [][]byte) (bool, string) {
	macos := filepath.Dir(path)
	contents := filepath.Dir(macos)
	if filepath.Base(macos) != "MacOS" || filepath.Base(contents) != "Contents" ||
		!strings.HasSuffix(filepath.Dir(contents), ".app") {
		return false, ""
	}
	f, st, err := openBinary(filepath.Join(contents, "Info.plist"))
	if err != nil {
		return true, ""
	}
	defer func() { _ = f.Close() }()
	if st.Size > maxPlist {
		return true, ""
	}
	plist := make([]byte, st.Size)
	if _, err := f.ReadAt(plist, 0); err != nil {
		return true, ""
	}
	for _, raw := range cds {
		cd, err := parseCodeDirectory(raw)
		if err != nil {
			return true, ""
		}
		want := cd.sealed(csSlotInfoPlist)
		if want == nil || !bytes.Equal(digest(cd.hashType, plist)[:cd.hashSize], want) {
			return true, ""
		}
	}
	return true, plistString(plist, "CFBundleShortVersionString")
}

// plistString is the string value of key in an XML property list's top
// dictionary; empty if there is none, and for a binary property list.
func plistString(plist []byte, key string) string {
	dec := xml.NewDecoder(bytes.NewReader(plist))
	dec.Strict = false
	depth, wantValue := 0, false
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth != 3 { // plist > dict > key|value
				continue
			}
			var text string
			if err := dec.DecodeElement(&text, &t); err != nil {
				return ""
			}
			depth--
			switch {
			case t.Name.Local == "key":
				wantValue = text == key
			case wantValue:
				if t.Name.Local == "string" {
					return strings.TrimSpace(text)
				}
				return ""
			}
		case xml.EndElement:
			depth--
		}
	}
}

// compareVersions compares dotted numeric versions: -1, 0 or 1, and false
// when either is not one.
func compareVersions(a, b string) (int, bool) {
	pa, oka := versionParts(a)
	pb, okb := versionParts(b)
	if !oka || !okb {
		return 0, false
	}
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x != y {
			if x < y {
				return -1, true
			}
			return 1, true
		}
	}
	return 0, true
}

func versionParts(v string) ([]int, bool) {
	if v == "" {
		return nil, false
	}
	var out []int
	for _, p := range strings.Split(v, ".") {
		if p == "" || len(p) > 9 || strings.Trim(p, "0123456789") != "" {
			return nil, false
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}
