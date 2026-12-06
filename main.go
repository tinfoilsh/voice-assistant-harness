// Command confidential-voice-harness serves spoken conversations from inside
// an enclave: it turns a caller's speech into a reply that is spoken back,
// using model services it reaches through the attested inference router.
package main

import (
	"cmp"
	"context"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/tinfoilsh/confidential-voice-harness/internal/api"
	"github.com/tinfoilsh/confidential-voice-harness/internal/upstream"
)

const (
	defaultAddr     = ":8443"
	defaultRouter   = "inference.tinfoil.sh"
	defaultSessions = 200
	attestLimit     = time.Minute
	headerLimit     = 10 * time.Second
)

func main() {
	sessions, _ := strconv.Atoi(os.Getenv("VOICE_MAX_SESSIONS"))
	addr := flag.String("addr", cmp.Or(os.Getenv("VOICE_ADDR"), defaultAddr), "listen address; the enclave's shim terminates TLS in front of it")
	router := flag.String("router", cmp.Or(os.Getenv("TINFOIL_ROUTER_ENCLAVE"), defaultRouter), "host of the inference router enclave")
	limit := flag.Int("max-sessions", cmp.Or(sessions, defaultSessions), "sessions served at once")
	flag.Parse()

	signalled, _ := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	attesting, cancel := context.WithTimeout(signalled, attestLimit)
	service, err := upstream.Attest(attesting, *router)
	cancel()
	if err != nil {
		slog.Error("verify the inference router", "router", *router, "error", err)
		os.Exit(1)
	}

	// Sessions end with the base context, so shutdown does not wait for them.
	// WriteTimeout stays unset: an event stream lasts as long as its session.
	server := &http.Server{
		Addr:              *addr,
		Handler:           api.New(service.For, *limit).Handler(),
		ReadHeaderTimeout: headerLimit,
		BaseContext:       func(net.Listener) context.Context { return signalled },
	}
	context.AfterFunc(signalled, func() { server.Shutdown(context.Background()) })

	slog.Info("listening", "addr", *addr, "router", *router, "max_sessions", *limit)
	if err := server.ListenAndServe(); err != http.ErrServerClosed {
		slog.Error("serve", "error", err)
		os.Exit(1)
	}
}
