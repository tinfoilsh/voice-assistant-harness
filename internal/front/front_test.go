package front

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tinfoilsh/voice-assistant-harness/internal/channel"
	"github.com/tinfoilsh/voice-assistant-harness/internal/channel/channeltest"
	"github.com/tinfoilsh/voice-assistant-harness/internal/link"
	"github.com/tinfoilsh/voice-assistant-harness/internal/voice"
	"github.com/tinfoilsh/voice-assistant-harness/internal/worker"
)

const (
	testWait    = 5 * time.Second
	firstKey    = "first"
	secondKey   = "second"
	refusedKey  = "refused"
	heardWords  = "what was said"
	replyWords  = "A short answer."
	replyPCMLen = 4800
)

// services stands in for the model services and records the credential each
// reply was made with.
type services struct {
	mu          sync.Mutex
	credentials []string
}

func (s *services) upstream(credential func() string, refused func()) voice.Upstream {
	return &stub{services: s, credential: credential, refused: refused}
}

func (s *services) used() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.credentials...)
}

type stub struct {
	services   *services
	credential func() string
	refused    func()
}

func (u *stub) Transcribe(ctx context.Context, model string, partial func(string), state func(string, string)) voice.Transcriber {
	return &stubTranscriber{}
}

func (u *stub) Chat(ctx context.Context, request voice.ChatRequest, delta func(voice.ChatDelta)) (voice.ChatResult, error) {
	credential := u.credential()
	u.services.mu.Lock()
	u.services.credentials = append(u.services.credentials, credential)
	u.services.mu.Unlock()
	if credential == "Bearer "+refusedKey {
		u.refused()
		return voice.ChatResult{}, context.Canceled
	}
	delta(voice.ChatDelta{Text: replyWords})
	return voice.ChatResult{FinishReason: "stop"}, nil
}

func (u *stub) Decide(context.Context, voice.DecisionRequest) (float64, error) { return 1, nil }

func (u *stub) Diarize(context.Context, func(string, string)) voice.Diarizer { return nil }

func (u *stub) Speak(ctx context.Context, request voice.SpeechRequest, audio func([]byte)) error {
	pcm := make([]byte, replyPCMLen)
	for index := 0; index < len(pcm); index += 2 {
		pcm[index+1] = 0x10
	}
	audio(pcm)
	return nil
}

type stubTranscriber struct {
	mu       sync.Mutex
	buffered bool
}

func (t *stubTranscriber) Append([]byte) {
	t.mu.Lock()
	t.buffered = true
	t.mu.Unlock()
}

func (t *stubTranscriber) Commit() <-chan voice.Transcript {
	final := make(chan voice.Transcript, 1)
	t.mu.Lock()
	if t.buffered {
		final <- voice.Transcript{Text: heardWords}
	} else {
		final <- voice.Transcript{}
	}
	t.buffered = false
	t.mu.Unlock()
	return final
}

func (t *stubTranscriber) Close() {}

type harness struct {
	t        *testing.T
	front    *Front
	key      *ecdh.PrivateKey
	services *services
	url      string
	// starts counts the workers started; a worker becomes ready once held
	// is closed.
	starts atomic.Int32
	held   atomic.Pointer[chan struct{}]
}

// newHarness serves callers with workers that run in the test's process.
func newHarness(t *testing.T, limit int) *harness {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, key: key, services: &services{}}
	h.front = New(key, h.startWorker, limit, 1)
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go h.front.Run(ctx)
	listener := httptest.NewServer(h.front.Handler())
	t.Cleanup(listener.Close)
	h.url = listener.URL + PathRealtime
	return h
}

func (h *harness) startWorker() (*Worker, error) {
	near, end, err := link.Pair()
	if err != nil {
		return nil, err
	}
	far, err := link.Open(end)
	if err != nil {
		return nil, err
	}
	gone := make(chan struct{})
	h.starts.Add(1)
	held := h.held.Load()
	go func() {
		defer close(gone)
		if held != nil {
			<-*held
		}
		if far.Send(link.Ready, nil) == nil {
			worker.Serve(context.Background(), far, h.key.PublicKey().Bytes(), h.services.upstream)
		}
	}()
	return &Worker{Link: near, Stop: func() { far.Close() }, Gone: gone}, nil
}

func (h *harness) awaitStarts(want int32) {
	h.t.Helper()
	deadline := time.Now().Add(testWait)
	for h.starts.Load() != want {
		if time.Now().After(deadline) {
			h.t.Fatalf("%d workers were started, want %d", h.starts.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *harness) awaitRunning(want int) {
	h.t.Helper()
	deadline := time.Now().Add(testWait)
	for len(h.front.slots) != want {
		if time.Now().After(deadline) {
			h.t.Fatalf("%d sessions are running, want %d", len(h.front.slots), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// call is one caller's channel.
type call struct {
	t      *testing.T
	ctx    context.Context
	socket *websocket.Conn
	caller *channeltest.Caller
}

func (h *harness) dial(header http.Header, protocols ...string) (*websocket.Conn, context.Context, error) {
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	h.t.Cleanup(cancel)
	socket, response, err := websocket.Dial(ctx, h.url, &websocket.DialOptions{HTTPHeader: header, Subprotocols: protocols})
	if err != nil {
		if response != nil {
			h.t.Logf("dial returned HTTP %d", response.StatusCode)
		}
		return nil, ctx, err
	}
	h.t.Cleanup(func() { socket.CloseNow() })
	socket.SetReadLimit(channel.MaxMessage)
	return socket, ctx, nil
}

// open completes the handshake of a caller whose request carries header.
func (h *harness) open(header http.Header) *call {
	h.t.Helper()
	socket, ctx, err := h.dial(header, channel.Subprotocol)
	if err != nil {
		h.t.Fatal(err)
	}
	caller, err := channeltest.Call(ctx, channeltest.Socket{Conn: socket}, h.key.PublicKey().Bytes())
	if err != nil {
		h.t.Fatal(err)
	}
	return &call{t: h.t, ctx: ctx, socket: socket, caller: caller}
}

func (c *call) send(event any) {
	c.t.Helper()
	data, _ := json.Marshal(event)
	if err := c.caller.Write(c.ctx, data, channeltest.Piece); err != nil {
		c.t.Fatal(err)
	}
}

// start is a caller's first event.
func start(credential string, config *voice.ConfigUpdate) map[string]any {
	first := map[string]any{"type": voice.ClientSessionUpdate}
	if credential != "" {
		first["credential"] = credential
	}
	if config != nil {
		first["session"] = config
	}
	return first
}

func (c *call) await(kind string) voice.ServerEvent {
	c.t.Helper()
	for {
		data, err := c.caller.Read(c.ctx)
		if err != nil {
			c.t.Fatalf("no %q event arrived: %v", kind, err)
		}
		var event voice.ServerEvent
		json.Unmarshal(data, &event)
		if event.Type == kind {
			return event
		}
	}
}

// awaitClosed reads until the channel ends and returns the status it closed with.
func (c *call) awaitClosed() websocket.StatusCode {
	c.t.Helper()
	for {
		if _, _, err := c.socket.Read(c.ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

func played(response string, samples int) voice.ClientEvent {
	return voice.ClientEvent{Type: voice.ClientPlayback, Response: response, PlayedSamples: &samples, Started: true, Drained: true}
}

// turn speaks one turn and returns the conversation once its reply was heard.
func (c *call) turn() []voice.Message {
	c.t.Helper()
	c.send(voice.ClientEvent{Type: voice.ClientAudio, Audio: make([]byte, 640)})
	c.send(voice.ClientEvent{Type: voice.ClientTurnEnd})
	if said := c.await(voice.ServerTranscriptFinal); said.Text != heardWords {
		c.t.Fatalf("transcript %q", said.Text)
	}
	started := c.await(voice.ServerResponseStart)
	if audio := c.await(voice.ServerAudio); len(audio.Audio) != replyPCMLen {
		c.t.Fatalf("audio event carries %d bytes", len(audio.Audio))
	}
	end := c.await(voice.ServerAudioEnd)
	c.send(played(started.Response, *end.Samples))
	history := c.await(voice.ServerHistory)
	if done := c.await(voice.ServerResponseDone); done.Done.Status != voice.StatusCompleted || done.Done.TextHeard != replyWords {
		c.t.Fatalf("reply ended as %+v", done.Done)
	}
	return history.Messages
}

func TestSpokenTurnsWithTheCredentialInTheChannel(t *testing.T) {
	h := newHarness(t, 4)
	speed := 1.0
	c := h.open(nil)
	c.send(start(firstKey, &voice.ConfigUpdate{Speed: &speed}))
	c.await(voice.ServerSessionReady)
	if history := c.turn(); len(history) != 2 || *history[1].Content != replyWords {
		t.Fatalf("history %+v", history)
	}
	// A new credential replaces the first without touching the settings.
	c.send(start(secondKey, nil))
	c.turn()
	if used := h.services.used(); len(used) != 2 || used[0] != "Bearer "+firstKey || used[1] != "Bearer "+secondKey {
		t.Fatalf("credentials used upstream: %q", used)
	}
	c.socket.Close(websocket.StatusNormalClosure, "")
	h.awaitRunning(0)
}

func TestCredentialOfTheRequestServesACallerWithoutOne(t *testing.T) {
	h := newHarness(t, 4)
	c := h.open(http.Header{"Authorization": {"Bearer " + firstKey}})
	c.send(start("", nil))
	c.await(voice.ServerSessionReady)
	c.turn()
	if used := h.services.used(); len(used) != 1 || used[0] != "Bearer "+firstKey {
		t.Fatalf("credentials used upstream: %q", used)
	}
}

func TestSessionsThatMayNotStart(t *testing.T) {
	h := newHarness(t, 4)
	fast := 9.0
	for name, first := range map[string]any{
		"no credential":          start("", nil),
		"another first event":    voice.ClientEvent{Type: voice.ClientText, Text: "Hello"},
		"a setting out of range": start(firstKey, &voice.ConfigUpdate{Speed: &fast}),
	} {
		c := h.open(nil)
		c.send(first)
		if refused := c.await(voice.ServerError); refused.Scope != "session" {
			t.Fatalf("%s: refused with %+v", name, refused)
		}
		if status := c.awaitClosed(); status != websocket.StatusNormalClosure {
			t.Fatalf("%s: the channel closed with %v", name, status)
		}
		h.awaitRunning(0)
	}
}

func TestRefusedCredentialEndsTheSession(t *testing.T) {
	h := newHarness(t, 4)
	c := h.open(nil)
	c.send(start(refusedKey, nil))
	c.await(voice.ServerSessionReady)
	c.send(voice.ClientEvent{Type: voice.ClientText, Text: "Hello"})
	for {
		closing := c.await(voice.ServerError)
		if closing.Scope == "session" {
			break
		}
	}
	c.awaitClosed()
	h.awaitRunning(0)
}

func TestCallersTheFrontTurnsAway(t *testing.T) {
	h := newHarness(t, 1)
	socket, ctx, err := h.dial(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := socket.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("a caller without the subprotocol was answered %v", err)
	}
	h.awaitRunning(0)

	c := h.open(nil)
	if err := c.socket.Write(c.ctx, websocket.MessageText, []byte(`{"type":"text"}`)); err != nil {
		t.Fatal(err)
	}
	c.awaitClosed()
	h.awaitRunning(0)

	h.open(nil)
	if _, _, err := h.dial(nil, channel.Subprotocol); err == nil {
		t.Fatal("a caller beyond the limit was accepted")
	}
}

func TestCallerWithoutASpareWorkerStartsItsOwn(t *testing.T) {
	h := newHarness(t, 4)
	h.awaitStarts(1)
	held := make(chan struct{})
	h.held.Store(&held)

	opened := make(chan error, 2)
	for range 2 {
		go func() {
			socket, ctx, err := h.dial(nil, channel.Subprotocol)
			if err == nil {
				_, err = channeltest.Call(ctx, channeltest.Socket{Conn: socket}, h.key.PublicKey().Bytes())
			}
			opened <- err
		}()
	}
	// One caller takes the spare worker, which is replaced; the other does
	// not wait for the replacement.
	h.awaitStarts(3)
	close(held)
	for range 2 {
		if err := <-opened; err != nil {
			t.Fatal(err)
		}
	}
}

func TestSilentCallerLosesItsWorker(t *testing.T) {
	h := newHarness(t, 4)
	h.front.startLimit = 100 * time.Millisecond
	socket, ctx, err := h.dial(nil, channel.Subprotocol)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := socket.Read(ctx); err == nil {
		t.Fatal("a caller that sent nothing received a message")
	}
	h.awaitRunning(0)
}

// TestWorkerGetsOneExchange has a worker ask the front twice for the
// enclave's part of a handshake.
func TestWorkerGetsOneExchange(t *testing.T) {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	peer, _ := ecdh.X25519().GenerateKey(rand.Reader)
	answers := make(chan int, 1)
	start := func() (*Worker, error) {
		near, end, err := link.Pair()
		if err != nil {
			return nil, err
		}
		far, err := link.Open(end)
		if err != nil {
			return nil, err
		}
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			far.Send(link.Ready, nil)
			// Wait for the caller, then ask twice.
			if _, _, err := far.Receive(); err != nil {
				return
			}
			count := 0
			for range 2 {
				far.Send(link.Exchange, peer.PublicKey().Bytes())
				if kind, secret, err := far.Receive(); err == nil && kind == link.Exchange && len(secret) == 32 {
					count++
				}
			}
			answers <- count
		}()
		return &Worker{Link: near, Stop: func() { far.Close() }, Gone: gone}, nil
	}
	f := New(key, start, 1, 1)
	ctx, stop := context.WithTimeout(context.Background(), testWait)
	defer stop()
	go f.Run(ctx)
	listener := httptest.NewServer(f.Handler())
	defer listener.Close()
	socket, _, err := websocket.Dial(ctx, listener.URL+PathRealtime, &websocket.DialOptions{Subprotocols: []string{channel.Subprotocol}})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	go socket.Read(ctx)
	socket.Write(ctx, websocket.MessageBinary, []byte("first message"))
	select {
	case count := <-answers:
		if count != 1 {
			t.Fatalf("the front answered %d exchanges", count)
		}
	case <-ctx.Done():
		t.Fatal("the worker was not answered")
	}
}
