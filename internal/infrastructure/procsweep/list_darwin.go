package procsweep

import (
	"time"

	"golang.org/x/sys/unix"
)

// listProcs is every process on the machine, from the kernel's process
// table: the ppid chain crosses users (launchd is root's).
func listProcs() ([]Proc, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	out := make([]Proc, 0, len(kps))
	for _, kp := range kps {
		out = append(out, Proc{
			PID:   int(kp.Proc.P_pid),
			PPID:  int(kp.Eproc.Ppid),
			UID:   int(kp.Eproc.Ucred.Uid),
			Start: time.Unix(kp.Proc.P_starttime.Sec, int64(kp.Proc.P_starttime.Usec)*1000),
			Name:  unix.ByteSliceToString(kp.Proc.P_comm[:]),
		})
	}
	return out, nil
}

// bootTime is when the machine booted (kern.boottime).
func bootTime() (time.Time, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(tv.Sec, int64(tv.Usec)*1000), nil
}
