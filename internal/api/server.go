// Package api serves spoken conversations to clients.
//
// A browser opens a session with POST /v1/voice/sessions and reads the
// session's events from the response, which stays open for as long as the
// session lives. It sends its own events with POST /v1/voice/events. Both
// bodies travel sealed to the enclave, and the value that names a session is
// only ever sent inside them.
//
// A client that can pin the enclave's TLS key may use the WebSocket at
// /v1/voice/realtime instead, with one event per message in both directions.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/tinfoilsh/confidential-voice-harness/internal/voice"
)

const (
	PathSessions = "/v1/voice/sessions"
	PathEvents   = "/v1/voice/events"
	PathRealtime = "/v1/voice/realtime"
	PathHealth   = "/healthz"

	// maxRequestBytes bounds one request body or WebSocket message. A
	// conversation a client supplies is the largest of them.
	maxRequestBytes = 8 << 20
	// maxQueuedBytes bounds the events held for a client that is not reading.
	maxQueuedBytes = 4 << 20
	// sessionNameBytes is the entropy of the value that names a session.
	sessionNameBytes = 32
	// keepAlive is how often a quiet event stream carries a comment, so
	// that intermediaries keep it open.
	keepAlive = 15 * time.Second
	// IdleLimit is how long a session lives without a request from its
	// client. A client that has nothing to say sends an empty request.
	IdleLimit = 2 * time.Minute
	// writeLimit is how long a client may take to accept what is written to
	// its event stream.
	writeLimit = 30 * time.Second

	reasonSlowClient = "the client stopped reading"
	reasonIdle       = "no request from the client in time"

	scopeSession  = "session"
	scopeProtocol = "protocol"
)

// Server holds the sessions under way.
type Server struct {
	upstream func(credential func() string) voice.Upstream
	limit    int
	idle     time.Duration

	mu       sync.Mutex
	sessions map[[sha256.Size]byte]*connection
}

// connection is one session and the queue of events for its client.
type connection struct {
	session *voice.Session
	queue   *queue
	// credential is the Authorization header of the client's latest request.
	credential atomic.Pointer[string]
	// end closes the connection for the reason it is given.
	end context.CancelCauseFunc

	idle *time.Timer

	// mu orders the client's requests.
	mu      sync.Mutex
	nextSeq int
	closed  bool
}

// New returns a server that runs at most limit sessions at once, each on the
// model services upstream gives for its caller's credential.
func New(upstream func(credential func() string) voice.Upstream, limit int) *Server {
	return &Server{upstream: upstream, limit: limit, idle: IdleLimit, sessions: map[[sha256.Size]byte]*connection{}}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+PathSessions, s.open)
	mux.HandleFunc("POST "+PathEvents, s.events)
	mux.HandleFunc("GET "+PathRealtime, s.realtime)
	mux.HandleFunc("GET "+PathHealth, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return mux
}

type openRequest struct {
	Session *voice.ConfigUpdate `json:"session"`
}

type eventsRequest struct {
	Session string `json:"session"`
	// Seq numbers a session's requests from 1, so that each is applied once
	// and in order.
	Seq    int                 `json:"seq"`
	Events []voice.ClientEvent `json:"events"`
}

type failure struct {
	Error string `json:"error"`
	// Expected is the seq the session is waiting for.
	Expected int `json:"expected,omitempty"`
}

func refuse(w http.ResponseWriter, status int, body failure) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func decode(w http.ResponseWriter, r *http.Request, into any) bool {
	body := http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if err := json.NewDecoder(body).Decode(into); err != nil {
		refuse(w, http.StatusBadRequest, failure{Error: "the request body must be a JSON object of at most 8 MiB"})
		return false
	}
	return true
}

// start runs a session for the request and returns its connection and the
// name its client uses for it. The connection ends with ctx.
func (s *Server) start(ctx context.Context, r *http.Request, initial *voice.ConfigUpdate) (*connection, string, context.Context, error) {
	random := make([]byte, sessionNameBytes)
	rand.Read(random)
	name := base64.RawURLEncoding.EncodeToString(random)
	key := sha256.Sum256([]byte(name))

	authorization := r.Header.Get("Authorization")
	if authorization == "" {
		return nil, "", nil, errNoCredential
	}
	ctx, end := context.WithCancelCause(ctx)
	c := &connection{queue: newQueue(maxQueuedBytes), end: end, nextSeq: 1}
	c.idle = time.AfterFunc(s.idle, func() { end(errors.New(reasonIdle)) })
	c.credential.Store(&authorization)
	c.session = voice.NewSession(ctx, name, s.upstream(func() string { return *c.credential.Load() }), c.emit)

	s.mu.Lock()
	if len(s.sessions) >= s.limit {
		s.mu.Unlock()
		c.idle.Stop()
		end(nil)
		return nil, "", nil, errBusy
	}
	s.sessions[key] = c
	running := len(s.sessions)
	s.mu.Unlock()
	slog.Info("session opened", "running", running)

	if err := c.session.Start(initial); err != nil {
		s.finish(c, name, time.Now())
		return nil, "", nil, err
	}
	return c, name, ctx, nil
}

var (
	errBusy         = errors.New("the service is running as many sessions as it can")
	errNoCredential = errors.New("the request carries no credential")
)

// status is the HTTP status for a session that could not start.
func status(err error) int {
	switch {
	case errors.Is(err, errBusy):
		return http.StatusServiceUnavailable
	case errors.Is(err, errNoCredential):
		return http.StatusUnauthorized
	}
	return http.StatusBadRequest
}

// finish ends a session and forgets it.
func (s *Server) finish(c *connection, name string, opened time.Time) {
	c.end(nil)
	c.idle.Stop()
	s.mu.Lock()
	delete(s.sessions, sha256.Sum256([]byte(name)))
	running := len(s.sessions)
	s.mu.Unlock()
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.session.Close()
	slog.Info("session closed", "running", running, "seconds", int(time.Since(opened).Seconds()))
}

// handle passes the client's events to the session, unless it has ended.
func (c *connection) handle(idle time.Duration, events ...voice.ClientEvent) {
	if c.closed {
		return
	}
	c.idle.Reset(idle)
	for _, event := range events {
		c.session.Handle(event)
	}
}

func (c *connection) emit(event voice.ServerEvent) {
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	if !c.queue.put(data) {
		c.end(errors.New(reasonSlowClient))
	}
}

func (s *Server) open(w http.ResponseWriter, r *http.Request) {
	var request openRequest
	if !decode(w, r, &request) {
		return
	}
	opened := time.Now()
	c, name, ctx, err := s.start(r.Context(), r, request.Session)
	if err != nil {
		refuse(w, status(err), failure{Error: err.Error()})
		return
	}
	defer s.finish(c, name, opened)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	stream := http.NewResponseController(w)
	quiet := time.NewTicker(keepAlive)
	defer quiet.Stop()
	for {
		var events [][]byte
		last := false
		select {
		case <-c.queue.ready:
			events = c.queue.take()
		case <-quiet.C:
		case <-ctx.Done():
			reason := context.Cause(ctx)
			if reason == context.Canceled {
				return
			}
			closing, _ := json.Marshal(voice.ServerEvent{Type: voice.ServerError, Scope: scopeSession, Message: reason.Error()})
			events, last = [][]byte{closing}, true
		}
		stream.SetWriteDeadline(time.Now().Add(writeLimit))
		if len(events) == 0 {
			fmt.Fprint(w, ": keep-alive\n\n")
		}
		for _, event := range events {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
		if stream.Flush() != nil || last {
			return
		}
	}
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	var request eventsRequest
	if !decode(w, r, &request) {
		return
	}
	s.mu.Lock()
	c := s.sessions[sha256.Sum256([]byte(request.Session))]
	s.mu.Unlock()
	if c == nil {
		refuse(w, http.StatusNotFound, failure{Error: "no such session"})
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if request.Seq != c.nextSeq {
		refuse(w, http.StatusConflict, failure{Error: "seq is out of order", Expected: c.nextSeq})
		return
	}
	c.nextSeq++
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		c.credential.Store(&authorization)
	}
	c.handle(s.idle, request.Events...)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) realtime(w http.ResponseWriter, r *http.Request) {
	socket, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer socket.CloseNow()
	socket.SetReadLimit(maxRequestBytes)
	opened := time.Now()
	c, name, ctx, err := s.start(r.Context(), r, nil)
	if err != nil {
		socket.Close(websocket.StatusTryAgainLater, err.Error())
		return
	}
	defer s.finish(c, name, opened)

	go func() {
		for {
			_, data, err := socket.Read(ctx)
			if err != nil {
				c.end(nil)
				return
			}
			var event voice.ClientEvent
			if json.Unmarshal(data, &event) != nil {
				c.emit(voice.ServerEvent{Type: voice.ServerError, Scope: scopeProtocol, Message: "a message must be a JSON object"})
				continue
			}
			c.mu.Lock()
			c.handle(s.idle, event)
			c.mu.Unlock()
		}
	}()
	for {
		select {
		case <-c.queue.ready:
			for _, event := range c.queue.take() {
				if socket.Write(ctx, websocket.MessageText, event) != nil {
					return
				}
			}
		case <-ctx.Done():
			if reason := context.Cause(ctx); reason != context.Canceled {
				socket.Close(websocket.StatusPolicyViolation, reason.Error())
			} else {
				socket.Close(websocket.StatusNormalClosure, "")
			}
			return
		}
	}
}
