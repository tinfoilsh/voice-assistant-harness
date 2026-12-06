package confine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"

	llsys "github.com/landlock-lsm/go-landlock/landlock/syscall"
	"golang.org/x/sys/unix"
)

const (
	// probeEnv marks the test binary's run as the confined process. It holds
	// the address of a listener the worker must not reach and a file it must
	// not read.
	probeEnv = "CONFINE_PROBE"
	// scopedABI is the first Landlock version that scopes signals.
	scopedABI = 6
)

// findings is what a confined process found it could do.
type findings struct {
	// Refused maps each thing a worker must not do to the error it got,
	// empty when it was allowed.
	Refused map[string]string
	// Kept maps each thing a worker needs to the error it got.
	Kept map[string]string
}

func TestMain(m *testing.M) {
	if target := os.Getenv(probeEnv); target != "" {
		probe(target)
		return
	}
	os.Exit(m.Run())
}

func describe(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// probe confines the process and tries what a worker that was taken over
// would try.
func probe(target string) {
	var listener, secret string
	fmt.Sscan(target, &listener, &secret)
	parent := os.Getppid()
	if err := Worker(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	found := findings{Refused: map[string]string{}, Kept: map[string]string{}}
	try := func(name string, err error) { found.Refused[name] = describe(err) }

	_, err := os.ReadFile(secret)
	try("read another file", err)
	_, err = os.ReadFile("/proc/" + strconv.Itoa(parent) + "/environ")
	try("read another process's environment", err)
	try("write a file", os.WriteFile(filepath.Join(filepath.Dir(secret), "written"), []byte("x"), 0o600))
	_, err = net.Dial("tcp", listener)
	try("connect to another port", err)
	_, err = net.Listen("tcp", "127.0.0.1:0")
	try("serve connections", err)
	try("signal another process", syscall.Kill(parent, 0))
	try("trace another process", unix.PtraceAttach(parent))
	_, _, errno := unix.Syscall6(unix.SYS_PROCESS_VM_READV, uintptr(parent), 0, 0, 0, 0, 0)
	try("read another process's memory", errno)
	_, err = syscall.ForkExec("/bin/true", []string{"true"}, &syscall.ProcAttr{})
	try("start a program", err)
	_, err = unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	try("open a Unix socket", err)
	_, err = unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW, 0)
	try("open a netlink socket", err)
	_, err = unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE|unix.PROT_EXEC, unix.MAP_ANON|unix.MAP_PRIVATE)
	try("map memory to write and run", err)

	// A worker still runs on many threads and still reaches the services'
	// port: nothing listens there in a test, which is not a refusal.
	var threads sync.WaitGroup
	for range 16 {
		threads.Go(func() { syscall.Getpid() })
	}
	threads.Wait()
	if _, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(servicePort)); err != nil && !errors.Is(err, syscall.ECONNREFUSED) {
		found.Kept["connect to the services' port"] = err.Error()
	}
	if _, err := os.ReadFile("/etc/hosts"); err != nil {
		found.Kept["read the name resolution settings"] = err.Error()
	}
	json.NewEncoder(os.Stdout).Encode(found)
}

func TestWorkerReachesNothingOfAnotherCaller(t *testing.T) {
	if version, err := llsys.LandlockGetABIVersion(); err != nil || version < scopedABI {
		t.Skipf("the kernel's Landlock is version %d, a worker needs %d: %v", version, scopedABI, err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("another caller's words"), 0o644); err != nil {
		t.Fatal(err)
	}
	confined := exec.Command(os.Args[0])
	confined.Env = []string{probeEnv + "=" + listener.Addr().String() + " " + secret}
	confined.Stderr = os.Stderr
	output, err := confined.Output()
	if err != nil {
		t.Fatalf("the confined process failed: %v", err)
	}
	var found findings
	if err := json.Unmarshal(output, &found); err != nil {
		t.Fatalf("the confined process reported %q", output)
	}
	if len(found.Refused) == 0 {
		t.Fatal("the confined process tried nothing")
	}
	for attempt, refusal := range found.Refused {
		if refusal == "" {
			t.Errorf("a confined worker could %s", attempt)
		}
	}
	for need, failure := range found.Kept {
		t.Errorf("a confined worker could not %s: %s", need, failure)
	}
	t.Logf("refusals: %v", found.Refused)
}
