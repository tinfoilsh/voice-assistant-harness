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
// change what the process may see, or serve connections. The front and the
// other workers run as the same user, so the calls that act on another
// process of one's own user are among them, as are the kinds of memory that
// outlive a process or are counted against none.
var refused = []string{
	"ptrace", "process_vm_readv", "process_vm_writev", "process_madvise", "kcmp",
	"pidfd_open", "pidfd_getfd", "pidfd_send_signal",
	"setpriority", "sched_setaffinity", "sched_setscheduler", "sched_setparam", "sched_setattr",
	"ioprio_set", "migrate_pages", "move_pages",
	"shmget", "shmat", "shmdt", "shmctl", "msgget", "msgsnd", "msgrcv", "msgctl",
	"semget", "semop", "semtimedop", "semctl",
	"mq_open", "mq_unlink", "mq_timedsend", "mq_timedreceive", "mq_notify", "mq_getsetattr",
	"inotify_init", "inotify_init1", "inotify_add_watch", "fanotify_init", "fanotify_mark",
	"chmod", "fchmod", "fchmodat", "fchmodat2", "chown", "fchown", "lchown", "fchownat",
	"utime", "utimes", "utimensat", "futimesat",
	"execve", "execveat", "fork", "vfork", "setsid", "setpgid",
	"setns", "unshare", "mount", "umount2", "pivot_root", "chroot",
	"open_tree", "move_mount", "fsopen", "fsmount", "fsconfig", "mount_setattr",
	"bpf", "perf_event_open", "userfaultfd", "io_uring_setup", "io_uring_enter", "io_uring_register",
	"memfd_create", "memfd_secret", "keyctl", "add_key", "request_key",
	"init_module", "finit_module", "delete_module", "kexec_load", "kexec_file_load",
	"name_to_handle_at", "open_by_handle_at",
	"listen", "accept", "accept4", "socketpair",
}

// lastClock is the highest of the clocks that are not another process's or
// thread's processor time.
const lastClock = unix.CLOCK_TAI

// refusedWhen are system calls refused for some arguments: clone unless it
// starts a thread; socket unless it is an Internet socket for TCP or UDP;
// the limits of a process other than this one; a send that opens a TCP
// connection, which the rule for connections does not see; and the clock of
// another process's processor time.
var refusedWhen = []seccomp.NameWithConditions{
	{Name: "clone", Conditions: seccomp.ArgumentConditions{{Argument: 0, Operation: seccomp.BitsNotSet, Value: unix.CLONE_THREAD}}},
	{Name: "prlimit64", Conditions: seccomp.ArgumentConditions{{Argument: 0, Operation: seccomp.NotEqual, Value: 0}}},
	{Name: "sendto", Conditions: seccomp.ArgumentConditions{{Argument: 3, Operation: seccomp.BitsSet, Value: unix.MSG_FASTOPEN}}},
	{Name: "sendmsg", Conditions: seccomp.ArgumentConditions{{Argument: 2, Operation: seccomp.BitsSet, Value: unix.MSG_FASTOPEN}}},
	{Name: "sendmmsg", Conditions: seccomp.ArgumentConditions{{Argument: 3, Operation: seccomp.BitsSet, Value: unix.MSG_FASTOPEN}}},
	{Name: "clock_gettime", Conditions: seccomp.ArgumentConditions{{Argument: 0, Operation: seccomp.GreaterThan, Value: lastClock}}},
	{Name: "socket", Conditions: seccomp.ArgumentConditions{
		{Argument: 2, Operation: seccomp.GreaterThan, Value: 0},
		{Argument: 2, Operation: seccomp.LessThan, Value: unix.IPPROTO_TCP},
	}},
	{Name: "socket", Conditions: seccomp.ArgumentConditions{
		{Argument: 2, Operation: seccomp.GreaterThan, Value: unix.IPPROTO_TCP},
		{Argument: 2, Operation: seccomp.LessThan, Value: unix.IPPROTO_UDP},
	}},
	{Name: "socket", Conditions: seccomp.ArgumentConditions{{Argument: 2, Operation: seccomp.GreaterThan, Value: unix.IPPROTO_UDP}}},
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
// services and use the descriptors it already holds. beside are the TCP
// ports of the enclave's own services that a worker reaches too.
func Worker(beside ...uint16) error {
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
	rules := []landlock.Rule{
		landlock.ROFiles("/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf").IgnoreIfMissing(),
		landlock.RODirs("/etc/ssl/certs").IgnoreIfMissing(),
		landlock.ConnectTCP(servicePort),
	}
	for _, port := range beside {
		rules = append(rules, landlock.ConnectTCP(port))
	}
	// Signals and abstract Unix sockets are scoped to this process as well.
	err := landlock.V6.Restrict(rules...)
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
