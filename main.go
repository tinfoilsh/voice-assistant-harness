// Command voice-harness serves spoken conversations from inside
// an enclave: it turns a caller's speech into a reply that is spoken back,
// using model services it reaches through the attested inference router.
//
// The command runs as the front, which holds the callers' connections, and
// starts itself again as a worker for each caller. Where every worker gets a
// user id of its own, the command starts as a spawner with the privileges
// for that, and runs the front without them.
package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/tinfoilsh/voice-harness/internal/channel"
	"github.com/tinfoilsh/voice-harness/internal/confine"
	"github.com/tinfoilsh/voice-harness/internal/front"
	"github.com/tinfoilsh/voice-harness/internal/spawn"
	"github.com/tinfoilsh/voice-harness/internal/worker"
)

const (
	defaultAddr     = ":8443"
	defaultRouter   = "inference.tinfoil.sh"
	defaultKey      = "/run/tinfoil/keys/voice-session/private_key.pem"
	defaultSessions = 384
	defaultSpare    = 2
	headerLimit     = 10 * time.Second
	// workerCommand is the first argument of a worker process, followed by
	// the router's host, the enclave's public key, and the address of the
	// enclave's own service for replies, empty without one.
	workerCommand   = "worker"
	workerArguments = 5
	// frontCommand is the first argument of a front that asks a spawner for
	// its workers, over the descriptor it inherits after the standard ones.
	frontCommand      = "front"
	spawnerDescriptor = 3
	// workerIDsVariable set to uniqueIDs runs every worker under a user id of
	// its own. The container then starts as root with the capabilities KILL,
	// SETGID and SETUID and no other, and the front runs as the owner of the
	// session key.
	workerIDsVariable = "VOICE_WORKER_IDS"
	uniqueIDs         = "unique"
	// publicKeyBytes is the length of an X25519 public key.
	publicKeyBytes = 32
)

func main() {
	if len(os.Args) == workerArguments && os.Args[1] == workerCommand {
		public, err := hex.DecodeString(os.Args[3])
		if err == nil {
			err = worker.Run(context.Background(), os.Args[2], os.Args[4], public)
		}
		if err != nil {
			slog.Error("worker", "error", err)
			os.Exit(1)
		}
		return
	}

	sessions, _ := strconv.Atoi(os.Getenv("VOICE_MAX_SESSIONS"))
	spares, _ := strconv.Atoi(os.Getenv("VOICE_SPARE_WORKERS"))
	addr := flag.String("addr", cmp.Or(os.Getenv("VOICE_ADDR"), defaultAddr), "listen address; the enclave's shim terminates TLS in front of it")
	router := flag.String("router", cmp.Or(os.Getenv("TINFOIL_ROUTER_ENCLAVE"), defaultRouter), "host of the inference router enclave")
	keyFile := flag.String("key", cmp.Or(os.Getenv("VOICE_KEY_FILE"), defaultKey), "X25519 private key of the callers' channels, endorsed by the enclave's attestation")
	limit := flag.Int("max-sessions", cmp.Or(sessions, defaultSessions), "sessions served at once, each in a process of its own")
	spare := flag.Int("spare-workers", cmp.Or(spares, defaultSpare), "workers kept ready for the next callers")
	responder := flag.String("responder", os.Getenv("VOICE_RESPONDER_URL"), "address of a chat completions service of this enclave that writes the replies, in place of the router's language model")
	arguments := os.Args[1:]
	asksSpawner := len(arguments) > 0 && arguments[0] == frontCommand
	if asksSpawner {
		arguments = arguments[1:]
	}
	flag.CommandLine.Parse(arguments)
	if _, err := worker.ResponderPort(*responder); err != nil {
		slog.Error("unusable setting", "responder", *responder, "error", err)
		os.Exit(1)
	}

	self, err := os.Executable()
	if err != nil {
		slog.Error("find the program", "error", err)
		os.Exit(1)
	}
	if ids := os.Getenv(workerIDsVariable); !asksSpawner && ids != "" {
		if ids != uniqueIDs {
			slog.Error("unknown setting", "variable", workerIDsVariable, "value", ids, "want", uniqueIDs)
			os.Exit(1)
		}
		os.Exit(superviseFront(self, arguments, *keyFile, *router, *responder))
	}

	key, err := channel.LoadKey(*keyFile)
	if err != nil {
		slog.Error("load the session key", "file", *keyFile, "error", err)
		os.Exit(1)
	}
	if err := confine.Undumpable(); err != nil {
		slog.Error("make the process undumpable", "error", err)
		os.Exit(1)
	}
	start := front.Spawn(self, workerCommand, *router, hex.EncodeToString(key.PublicKey().Bytes()), *responder)
	if asksSpawner {
		spawner, err := spawn.Connect(os.NewFile(spawnerDescriptor, "spawner"), key.PublicKey().Bytes())
		if err != nil {
			slog.Error("reach the spawner", "error", err)
			os.Exit(1)
		}
		start = spawner.Start
	}
	signalled, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	callers := front.New(key, start, *limit, *spare)
	go callers.Run(signalled)

	// Sessions end with the base context, so shutdown does not wait for them.
	server := &http.Server{
		Addr:              *addr,
		Handler:           callers.Handler(),
		ReadHeaderTimeout: headerLimit,
		BaseContext:       func(net.Listener) context.Context { return signalled },
	}
	context.AfterFunc(signalled, func() { server.Shutdown(context.Background()) })

	slog.Info("listening", "addr", *addr, "router", *router, "responder", *responder, "max_sessions", *limit, "spare_workers", *spare, "worker_ids", asksSpawner)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		slog.Error("serve", "error", err)
		os.Exit(1)
	}
}

// superviseFront runs the front as the owner of the session key, without the
// privileges of this process, and starts the front's workers, each under a
// user id of its own. It returns the front's exit status.
func superviseFront(self string, arguments []string, keyFile, router, responder string) int {
	if err := spawn.Check(); err != nil {
		slog.Error("start the spawner", "error", err)
		return 1
	}
	// Root without the capability that passes over file permissions sees who
	// owns the key and cannot read it.
	info, err := os.Stat(keyFile)
	if err != nil {
		slog.Error("find the owner of the session key", "file", keyFile, "error", err)
		return 1
	}
	owner, known := info.Sys().(*syscall.Stat_t)
	if !known || owner.Uid == 0 {
		slog.Error("the session key must belong to a user other than root, as whom the front runs", "file", keyFile)
		return 1
	}
	requests, asker, err := spawn.Pair()
	if err != nil {
		slog.Error("open the spawner's socket", "error", err)
		return 1
	}
	process := exec.Command(self, append([]string{frontCommand}, arguments...)...)
	process.Stdout, process.Stderr = os.Stdout, os.Stderr
	process.ExtraFiles = []*os.File{asker}
	process.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: owner.Uid, Gid: owner.Gid}}
	if err := process.Start(); err != nil {
		slog.Error("start the front", "error", err)
		return 1
	}
	asker.Close()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		for received := range signals {
			process.Process.Signal(received)
		}
	}()
	slog.Info("workers get user ids of their own", "first", spawn.FirstID, "front_user", owner.Uid, "front_group", owner.Gid)
	err = spawn.Serve(requests, func(public []byte) ([]string, error) {
		if len(public) != publicKeyBytes {
			return nil, errors.New("the front did not name the enclave's public key")
		}
		return []string{self, workerCommand, router, hex.EncodeToString(public), responder}, nil
	}, true)
	if err != nil {
		slog.Error("spawner", "error", err)
		process.Process.Kill()
	}
	if err := process.Wait(); err != nil {
		slog.Error("the front ended", "error", err)
	}
	if status := process.ProcessState.ExitCode(); status >= 0 {
		return status
	}
	return 1
}
