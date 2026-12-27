package scrape

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// alone takes from the process, for good, what its unit cannot take without Go's threads: a child, another program in its
// place, and a core dump. systemd and systemd-coredump log each child that crashes, which the unit's limit on what it logs
// does not count, so whoever breaks in could push everything else out of the machine's journal.
func alone() error {
	for _, set := range [][2]int{{unix.PR_SET_NO_NEW_PRIVS, 1}, {unix.PR_SET_DUMPABLE, 0}} {
		if err := unix.Prctl(set[0], uintptr(set[1]), 0, 0, 0); err != nil {
			return err
		}
	}
	const call, first = 0, 16 // where seccomp has the call's number and its first argument, whose lower half comes first
	load := func(at uint32) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_LD | unix.BPF_W | unix.BPF_ABS, K: at}
	}
	jump := func(how uint16, k uint32, yes, no uint8) unix.SockFilter {
		return unix.SockFilter{Code: unix.BPF_JMP | how | unix.BPF_K, K: k, Jt: yes, Jf: no} // how many lines it passes over
	}
	end := func(how uint32) unix.SockFilter { return unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K, K: how} }
	filter := []unix.SockFilter{
		load(call),
		jump(unix.BPF_JEQ, unix.SYS_CLONE, 5, 0),
		jump(unix.BPF_JEQ, unix.SYS_PRCTL, 6, 0),
		jump(unix.BPF_JEQ, unix.SYS_EXECVE, 7, 0),
		jump(unix.BPF_JEQ, unix.SYS_EXECVEAT, 6, 0),
		jump(unix.BPF_JEQ, unix.SYS_CLONE3, 5, 0), // its flags are where no filter can read them
		end(unix.SECCOMP_RET_ALLOW),
		load(first), // clone
		jump(unix.BPF_JSET, unix.CLONE_THREAD, 3, 2),
		load(first), // prctl
		jump(unix.BPF_JEQ, unix.PR_SET_DUMPABLE, 0, 1),
		end(unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)),
		end(unix.SECCOMP_RET_ALLOW),
	}
	p := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// For each thread that there is. It gives the ID of one that it cannot be for.
	if tid, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&p))); e != 0 {
		return e
	} else if tid != 0 {
		return unix.ESRCH
	}
	return nil
}
