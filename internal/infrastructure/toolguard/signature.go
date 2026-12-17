package toolguard

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime"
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
}

// Signatures is the platform's code-signing check, which tells a vendor's
// update from a plant (#224).
type Signatures interface {
	// Signer reads the team and identifier the binary's embedded signature
	// names, without checking it, cheaply enough to do for every recorded
	// entry. ok is false for a file that is not signed, is signed ad hoc,
	// or names no team.
	Signer(path string) (Signer, bool)
	// Verify checks the binary at path strictly: its signature is intact,
	// it was made with a Developer ID certificate Apple issued to want's
	// team, and it is want's identifier. Nil means all of that holds.
	Verify(ctx context.Context, path string, want Signer) error
}

var (
	// errRequirementUnmet: a valid signature, but not a Developer ID one
	// of the wanted team and identifier (ad hoc, Apple's own, another
	// vendor's, another of the vendor's programs).
	errRequirementUnmet = errors.New("not signed with the recorded Developer ID team and identifier")
	// errUnsigned: no signature at all.
	errUnsigned = errors.New("not signed")
)

// PlatformSignatures is the code-signing check of this platform: codesign
// on macOS, from /usr/bin and never from PATH, whose user-writable
// directories are what the guard watches. Nil elsewhere, which keeps every
// change a change.
func PlatformSignatures() Signatures {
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

// verifyTimeout bounds one check: codesign hashes the whole binary, about
// a second for Claude Code's 200 MB.
const verifyTimeout = 2 * time.Minute

// Signer implements Signatures.
func (c *Codesign) Signer(path string) (Signer, bool) { return embeddedSigner(path) }

// Verify implements Signatures.
func (c *Codesign) Verify(ctx context.Context, path string, want Signer) error {
	req, err := requirement(want)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("toolguard: codesign: %q is not an absolute path", path)
	}
	ctx, cancel := context.WithTimeout(ctx, verifyTimeout)
	defer cancel()
	res, err := c.Run.Run(ctx, execx.Cmd{
		Name: c.Path, Dir: "/",
		Args: []string{"--verify", "--strict", "-R=" + req, path},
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

// requirement is the code requirement a vendor update must meet: Apple's
// anchor, a Developer ID intermediate and leaf (Developer ID Application),
// the recorded team in the leaf, and the recorded identifier. The team and
// identifier come from a file the box user could have written, so anything
// that cannot be quoted safely is refused rather than escaped.
func requirement(s Signer) (string, error) {
	if !teamID.MatchString(s.Team) || !identifier.MatchString(s.Identifier) {
		return "", fmt.Errorf("toolguard: not a Developer ID team and identifier: %q, %q", s.Team, s.Identifier)
	}
	return `anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and ` +
		`certificate leaf[field.1.2.840.113635.100.6.1.13] exists and ` +
		`certificate leaf[subject.OU] = "` + s.Team + `" and identifier "` + s.Identifier + `"`, nil
}

// Mach-O and code-signing constants (<mach-o/loader.h>, <mach-o/fat.h>,
// <Kernel/kern/cs_blobs.h>).
const (
	mhMagic                  = 0xfeedface
	mhMagic64                = 0xfeedfacf
	fatMagic                 = 0xcafebabe
	fatMagic64               = 0xcafebabf
	cpuArm64                 = 0x0100000c
	cpuAmd64                 = 0x01000007
	lcCodeSignature          = 0x1d
	csMagicEmbeddedSignature = 0xfade0cc0
	csMagicCodeDirectory     = 0xfade0c02
	csSlotCodeDirectory      = 0
	csAdhoc                  = 0x2
	csRuntime                = 0x10000
	csLinkerSigned           = 0x20000
	csSupportsTeamID         = 0x20200
)

// Bounds on what is read from a file the box user could have written.
const (
	maxFatArches   = 32
	maxLoadCmds    = 1 << 20
	maxSignature   = 64 << 20
	maxSignerField = 256
)

// codeDirectory is what the guard reads from a binary's code directory.
type codeDirectory struct {
	flags uint32
	ident string
	team  string
}

// embeddedSigner is the Developer ID signer the binary's embedded
// signature names, unchecked: the guard records it, and checks the
// signature only of a binary that replaced a recorded one.
func embeddedSigner(path string) (Signer, bool) {
	cd, ok := readCodeDirectory(path)
	if !ok || cd.flags&(csAdhoc|csLinkerSigned) != 0 || cd.team == "" || cd.ident == "" {
		return Signer{}, false
	}
	return Signer{Team: cd.team, Identifier: cd.ident}, true
}

// readCodeDirectory reads the code directory of path's Mach-O, the slice
// of this machine's architecture in a universal binary (the first slice
// if there is none). ok is false for anything else.
func readCodeDirectory(path string) (codeDirectory, bool) {
	f, err := os.Open(path) //nolint:gosec // a recorded PATH entry, read not executed
	if err != nil {
		return codeDirectory{}, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return codeDirectory{}, false
	}
	off, ok := hostSlice(f)
	if !ok {
		return codeDirectory{}, false
	}
	sig, ok := signatureOf(f, off)
	if !ok {
		return codeDirectory{}, false
	}
	return parseCodeDirectory(sig)
}

// hostSlice is the offset of the thin Mach-O to read in f.
func hostSlice(f io.ReaderAt) (int64, bool) {
	var head [8]byte
	if _, err := f.ReadAt(head[:], 0); err != nil {
		return 0, false
	}
	magic := binary.BigEndian.Uint32(head[:4])
	if magic != fatMagic && magic != fatMagic64 {
		return 0, true
	}
	n := binary.BigEndian.Uint32(head[4:])
	if n == 0 || n > maxFatArches {
		return 0, false // a Java class file shares the magic
	}
	size := int64(20)
	if magic == fatMagic64 {
		size = 32
	}
	want := uint32(cpuArm64)
	if runtime.GOARCH == "amd64" {
		want = cpuAmd64
	}
	first := int64(-1)
	for i := range int64(n) {
		arch := make([]byte, size)
		if _, err := f.ReadAt(arch, 8+i*size); err != nil {
			return 0, false
		}
		var off int64
		if magic == fatMagic64 {
			off = int64(binary.BigEndian.Uint64(arch[8:])) //nolint:gosec // bounded by the reads that follow
		} else {
			off = int64(binary.BigEndian.Uint32(arch[8:]))
		}
		if binary.BigEndian.Uint32(arch[:4]) == want {
			return off, true
		}
		if first < 0 {
			first = off
		}
	}
	return first, true
}

// signatureOf reads the embedded signature of the thin Mach-O at off.
func signatureOf(f io.ReaderAt, off int64) ([]byte, bool) {
	var head [28]byte
	if _, err := f.ReadAt(head[:], off); err != nil {
		return nil, false
	}
	le := binary.LittleEndian
	var size int64
	switch le.Uint32(head[:4]) {
	case mhMagic:
		size = 28
	case mhMagic64:
		size = 32
	default:
		return nil, false
	}
	ncmds, sizeofcmds := le.Uint32(head[16:]), le.Uint32(head[20:])
	if sizeofcmds > maxLoadCmds {
		return nil, false
	}
	cmds := make([]byte, sizeofcmds)
	if _, err := f.ReadAt(cmds, off+size); err != nil {
		return nil, false
	}
	for range ncmds {
		if len(cmds) < 8 {
			return nil, false
		}
		cmd, cmdsize := le.Uint32(cmds), le.Uint32(cmds[4:])
		if cmdsize < 8 || int(cmdsize) > len(cmds) {
			return nil, false
		}
		if cmd == lcCodeSignature && cmdsize >= 16 {
			dataoff, datasize := le.Uint32(cmds[8:]), le.Uint32(cmds[12:])
			if datasize > maxSignature {
				return nil, false
			}
			sig := make([]byte, datasize)
			if _, err := f.ReadAt(sig, off+int64(dataoff)); err != nil {
				return nil, false
			}
			return sig, true
		}
		cmds = cmds[cmdsize:]
	}
	return nil, false
}

// parseCodeDirectory finds the code directory in an embedded signature (a
// big-endian super blob) and reads its flags, identifier and team.
func parseCodeDirectory(sig []byte) (codeDirectory, bool) {
	be := binary.BigEndian
	if len(sig) < 12 || be.Uint32(sig) != csMagicEmbeddedSignature {
		return codeDirectory{}, false
	}
	count := be.Uint32(sig[8:])
	for i := range count {
		at := 12 + int(i)*8
		if at+8 > len(sig) {
			return codeDirectory{}, false
		}
		if be.Uint32(sig[at:]) != csSlotCodeDirectory {
			continue
		}
		off := int(be.Uint32(sig[at+4:]))
		if off < 0 || off+52 > len(sig) {
			return codeDirectory{}, false
		}
		cd := sig[off:]
		if be.Uint32(cd) != csMagicCodeDirectory {
			return codeDirectory{}, false
		}
		out := codeDirectory{flags: be.Uint32(cd[12:])}
		var ok bool
		if out.ident, ok = cstring(cd, be.Uint32(cd[20:])); !ok {
			return codeDirectory{}, false
		}
		if be.Uint32(cd[8:]) >= csSupportsTeamID {
			if teamOff := be.Uint32(cd[48:]); teamOff != 0 {
				if out.team, ok = cstring(cd, teamOff); !ok {
					return codeDirectory{}, false
				}
			}
		}
		return out, true
	}
	return codeDirectory{}, false
}

// cstring is the NUL-terminated string at off in b.
func cstring(b []byte, off uint32) (string, bool) {
	if int(off) >= len(b) || off == 0 {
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
