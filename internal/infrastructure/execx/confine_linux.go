//go:build linux

package execx

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// confineExitCode is what the trampoline exits with when it cannot confine:
// EX_CONFIG, which kiln already reads as "the gate never ran", not as a
// verdict on the commit.
const confineExitCode = 78

// init is the trampoline. kiln re-executes itself with a plan in the
// environment; this applies the plan to the process and execs the command,
// which inherits the Landlock domain and cannot leave it. It runs before
// main, so nothing of kiln's own starts in a confined process.
func init() {
	raw, ok := os.LookupEnv(confinePlanEnv)
	if !ok {
		return
	}
	if err := enterConfinement(raw); err != nil {
		fmt.Fprintf(os.Stderr, "kiln: confine: %v\n", err)
		os.Exit(confineExitCode)
	}
}

func enterConfinement(raw string) error {
	var p confinePlan
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return fmt.Errorf("decode plan: %w", err)
	}
	// landlock_restrict_self is per thread, and execve keeps the calling
	// thread's domain. Restrict and exec on the same thread.
	runtime.LockOSThread()
	if err := applyLandlock(p); err != nil {
		return err
	}
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if len(kv) > len(confinePlanEnv) && kv[:len(confinePlanEnv)+1] == confinePlanEnv+"=" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, ConfinedEnv+"="+ConfinedLandlock)
	if err := syscall.Exec(p.Cmd, append([]string{p.Cmd}, p.Args...), env); err != nil { //nolint:gosec // the command kiln resolved before re-executing
		return fmt.Errorf("exec %s: %w", p.Cmd, err)
	}
	return nil
}

// LandlockAvailable reports whether this kernel can confine a command.
func LandlockAvailable() bool { return LandlockABI() > 0 }

// LandlockABI is the kernel's Landlock ABI version, or 0 without Landlock.
func LandlockABI() int {
	v, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0
	}
	return int(v)
}

const (
	fsRead = unix.LANDLOCK_ACCESS_FS_EXECUTE |
		unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR
	fsWriteV1 = unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
		unix.LANDLOCK_ACCESS_FS_REMOVE_DIR |
		unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR |
		unix.LANDLOCK_ACCESS_FS_MAKE_DIR |
		unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_FIFO |
		unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM
)

// handledAccess is every filesystem right this kernel's ABI knows. A right
// the ruleset does not handle is allowed everywhere, so handling all of them
// is what makes the grants below an allowlist.
func handledAccess(abi int) (all, write, dev uint64) {
	all = fsRead | fsWriteV1
	write = fsWriteV1
	dev = fsRead | unix.LANDLOCK_ACCESS_FS_WRITE_FILE
	if abi >= 2 {
		all |= unix.LANDLOCK_ACCESS_FS_REFER
		write |= unix.LANDLOCK_ACCESS_FS_REFER
	}
	if abi >= 3 {
		all |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
		write |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
		dev |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	if abi >= 5 {
		all |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
		dev |= unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	return all, write, dev
}

func applyLandlock(p confinePlan) error {
	abi := LandlockABI()
	if abi == 0 {
		return ErrConfineUnavailable
	}
	all, write, dev := handledAccess(abi)

	attr := unix.LandlockRulesetAttr{Handled_access_fs: all}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	ruleset := int(fd)
	defer func() { _ = unix.Close(ruleset) }()

	for _, dir := range p.RW {
		if err := allow(ruleset, dir, fsRead|write); err != nil {
			return fmt.Errorf("grant %s: %w", dir, err)
		}
	}
	// /dev/null, /dev/tty and friends are sinks every build writes to.
	if err := allow(ruleset, "/dev", dev); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("grant /dev: %w", err)
	}
	for _, dir := range p.RO {
		// A system directory this distribution does not have is not an
		// error; a grant the kernel refuses is.
		if err := allow(ruleset, dir, fsRead); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("grant %s: %w", dir, err)
		}
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("no_new_privs: %w", err)
	}
	if _, _, errno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, uintptr(ruleset), 0, 0); errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}
	return nil
}

func allow(ruleset int, path string, access uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = unix.Close(fd) }()

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		// Directory rights on a file are EINVAL; a file gets file rights.
		access &= unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_READ_FILE |
			unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE |
			unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	}
	rule := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(fd)} //nolint:gosec // an fd fits
	if _, _, errno := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(ruleset), unix.LANDLOCK_RULE_PATH_BENEATH,
		uintptr(unsafe.Pointer(&rule)), 0, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
