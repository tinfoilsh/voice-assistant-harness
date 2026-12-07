// Command voice-assistant-harness serves spoken conversations from inside
// an enclave: it turns a caller's speech into a reply that is spoken back,
// using model services it reaches through the attested inference router.
//
// The command runs as the front, which holds the callers' connections, and
// starts itself again as a worker for each caller.
package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/tinfoilsh/voice-assistant-harness/internal/channel"
	"github.com/tinfoilsh/voice-assistant-harness/internal/confine"
	"github.com/tinfoilsh/voice-assistant-harness/internal/front"
	"github.com/tinfoilsh/voice-assistant-harness/internal/worker"
)

const (
	defaultAddr     = ":8443"
	defaultRouter   = "inference.tinfoil.sh"
	defaultKey      = "/run/tinfoil/keys/voice-session/private_key.pem"
	defaultSessions = 64
	defaultSpare    = 2
	headerLimit     = 10 * time.Second
	// workerCommand is the first argument of a worker process, followed by
	// the router's host, the enclave's public key and the diarization
	// service's URL, which may be empty.
	workerCommand   = "worker"
	workerArguments = 5
)

func main() {
	if len(os.Args) == workerArguments && os.Args[1] == workerCommand {
		public, err := hex.DecodeString(os.Args[3])
		if err == nil {
			err = worker.Run(context.Background(), os.Args[2], public, os.Args[4])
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
	diarizers := flag.String("diarizers", os.Getenv("VOICE_DIARIZER_ENCLAVES"), "hosts of the enclaves that serve diarization, separated by commas; each is verified and gets the audio of the sessions that ask for speakers")
	keyFile := flag.String("key", cmp.Or(os.Getenv("VOICE_KEY_FILE"), defaultKey), "X25519 private key of the callers' channels, endorsed by the enclave's attestation")
	limit := flag.Int("max-sessions", cmp.Or(sessions, defaultSessions), "sessions served at once, each in a process of its own")
	spare := flag.Int("spare-workers", cmp.Or(spares, defaultSpare), "workers kept ready for the next callers")
	flag.Parse()

	key, err := channel.LoadKey(*keyFile)
	if err != nil {
		slog.Error("load the session key", "file", *keyFile, "error", err)
		os.Exit(1)
	}
	if err := confine.Undumpable(); err != nil {
		slog.Error("make the process undumpable", "error", err)
		os.Exit(1)
	}
	self, err := os.Executable()
	if err != nil {
		slog.Error("find the program", "error", err)
		os.Exit(1)
	}
	signalled, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	callers := front.New(key, front.Spawn(self, workerCommand, *router, hex.EncodeToString(key.PublicKey().Bytes()), *diarizers), *limit, *spare)
	go callers.Run(signalled)

	// Sessions end with the base context, so shutdown does not wait for them.
	server := &http.Server{
		Addr:              *addr,
		Handler:           callers.Handler(),
		ReadHeaderTimeout: headerLimit,
		BaseContext:       func(net.Listener) context.Context { return signalled },
	}
	context.AfterFunc(signalled, func() { server.Shutdown(context.Background()) })

	slog.Info("listening", "addr", *addr, "router", *router, "diarizers", *diarizers, "max_sessions", *limit, "spare_workers", *spare)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		slog.Error("serve", "error", err)
		os.Exit(1)
	}
}
