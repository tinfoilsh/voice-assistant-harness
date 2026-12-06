// Package confine takes from a process what its work does not need, so that
// a worker that was taken over through its caller's input reaches nothing of
// another caller: no other process, no file, and no network but the model
// services.
package confine

import (
	"fmt"
	"os"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"github.com/landlock-lsm/go-landlock/landlock"
	"golang.org/x/sys/unix"
)

const (
	// maxFiles bounds a worker's open connections and files.
	maxFiles = 128
	// maxDataBytes bounds a worker's memory.
	maxDataBytes = 1 << 30
	// servicePort is the only TCP port a worker may connect to.
	servicePort = 443
	// oomScore makes a worker the first process to go when memory runs out.
	oomScore = "1000"
)

// refused are the system calls that reach other processes, start programs,
// change what the process may see, or serve connections.
var refused = []string{
	"ptrace", "process_vm_readv", "process_vm_writev", "process_madvise", "kcmp",
	"pidfd_open", "pidfd_getfd", "pidfd_send_signal",
	"execve", "execveat", "fork", "vfork", "setsid", "setpgid",
	"setns", "unshare", "mount", "umount2", "pivot_root", "chroot",
	"open_tree", "move_mount", "fsopen", "fsmount", "fsconfig", "mount_setattr",
	"bpf", "perf_event_open", "userfaultfd", "io_uring_setup", "io_uring_enter", "io_uring_register",
	"memfd_create", "memfd_secret", "keyctl", "add_key", "request_key",
	"init_module", "finit_module", "delete_module", "kexec_load", "kexec_file_load",
	"name_to_handle_at", "open_by_handle_at",
	"listen", "accept", "accept4", "socketpair",
}

// refusedWhen are system calls refused for some arguments: clone unless it
// starts a thread, and socket unless it is an Internet socket.
var refusedWhen = []seccomp.NameWithConditions{
	{Name: "clone", Conditions: seccomp.ArgumentConditions{{Argument: 0, Operation: seccomp.BitsNotSet, Value: unix.CLONE_THREAD}}},
	{Name: "socket", Conditions: seccomp.ArgumentConditions{{Argument: 0, Operation: seccomp.LessThan, Value: unix.AF_INET}}},
	{Name: "socket", Conditions: seccomp.ArgumentConditions{{Argument: 0, Operation: seccomp.GreaterThan, Value: unix.AF_INET6}}},
	{Name: "socket", Conditions: seccomp.ArgumentConditions{
		{Argument: 0, Operation: seccomp.GreaterThan, Value: unix.AF_INET},
		{Argument: 0, Operation: seccomp.LessThan, Value: unix.AF_INET6},
	}},
}

// unsupported answers clone3 as a kernel without it would: its arguments are
// out of a filter's reach, and a thread library then falls back to clone.
var unsupported = seccomp.SyscallGroup{Action: seccomp.ActionErrno | seccomp.Action(unix.ENOSYS), Names: []string{"clone3"}}

// Undumpable keeps other processes of the same user from reading this
// process's memory and environment.
func Undumpable() error {
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}

// Worker confines the calling process for good. It may then read the name
// resolution settings and the certificate authorities, connect to the model
// services and use the descriptors it already holds.
func Worker() error {
	for resource, limit := range map[int]uint64{unix.RLIMIT_CORE: 0, unix.RLIMIT_NOFILE: maxFiles, unix.RLIMIT_DATA: maxDataBytes} {
		if err := unix.Setrlimit(resource, &unix.Rlimit{Cur: limit, Max: limit}); err != nil {
			return fmt.Errorf("set resource limit %d: %w", resource, err)
		}
	}
	if err := os.WriteFile("/proc/self/oom_score_adj", []byte(oomScore), 0); err != nil {
		return err
	}
	if err := Undumpable(); err != nil {
		return fmt.Errorf("make the process undumpable: %w", err)
	}
	if err := unix.Prctl(unix.PR_SET_MDWE, unix.PR_MDWE_REFUSE_EXEC_GAIN, 0, 0, 0); err != nil {
		return fmt.Errorf("refuse executable memory: %w", err)
	}
	// Signals and abstract Unix sockets are scoped to this process as well.
	err := landlock.V6.Restrict(
		landlock.ROFiles("/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf").IgnoreIfMissing(),
		landlock.RODirs("/etc/ssl/certs").IgnoreIfMissing(),
		landlock.ConnectTCP(servicePort),
	)
	if err != nil {
		return fmt.Errorf("apply Landlock: %w", err)
	}
	err = seccomp.LoadFilter(seccomp.Filter{
		NoNewPrivs: true,
		Flag:       seccomp.FilterFlagTSync,
		Policy: seccomp.Policy{
			DefaultAction: seccomp.ActionAllow,
			Syscalls:      []seccomp.SyscallGroup{{Action: seccomp.ActionErrno, Names: refused, NamesWithCondtions: refusedWhen}, unsupported},
		},
	})
	if err != nil {
		return fmt.Errorf("apply seccomp: %w", err)
	}
	return nil
}
