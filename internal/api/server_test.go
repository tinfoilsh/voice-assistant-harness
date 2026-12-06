package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tinfoilsh/confidential-voice-harness/internal/voice"
)

const (
	testWait    = 5 * time.Second
	firstKey    = "Bearer first"
	secondKey   = "Bearer second"
	heardWords  = "what was said"
	replyWords  = "A short answer."
	replyPCMLen = 4800
)

// services stands in for the model services and records the credential each
// request was made with.
type services struct {
	mu          sync.Mutex
	credentials []string
}

func (s *services) upstream(credential func() string) voice.Upstream {
	return &stub{services: s, credential: credential}
}

func (s *services) used() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.credentials...)
}

type stub struct {
	services   *services
	credential func() string
}

func (u *stub) note() {
	u.services.mu.Lock()
	u.services.credentials = append(u.services.credentials, u.credential())
	u.services.mu.Unlock()
}

func (u *stub) Transcribe(ctx context.Context, model string, partial func(string), state func(string, string)) voice.Transcriber {
	return &stubTranscriber{}
}

func (u *stub) Chat(ctx context.Context, request voice.ChatRequest, delta func(voice.ChatDelta)) (voice.ChatResult, error) {
	u.note()
	delta(voice.ChatDelta{Text: replyWords})
	return voice.ChatResult{FinishReason: "stop"}, nil
}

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
	server   *Server
	services *services
	url      string
	client   *http.Client
}

func newHarness(t *testing.T, limit int) *harness {
	t.Helper()
	models := &services{}
	server := New(models.upstream, limit)
	listener := httptest.NewServer(server.Handler())
	t.Cleanup(listener.Close)
	return &harness{t: t, server: server, services: models, url: listener.URL, client: listener.Client()}
}

func (h *harness) post(path, credential string, body any) *http.Response {
	h.t.Helper()
	data, _ := json.Marshal(body)
	request, _ := http.NewRequest(http.MethodPost, h.url+path, bytes.NewReader(data))
	if credential != "" {
		request.Header.Set("Authorization", credential)
	}
	response, err := h.client.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	return response
}

func (h *harness) running() int {
	h.server.mu.Lock()
	defer h.server.mu.Unlock()
	return len(h.server.sessions)
}

func (h *harness) awaitRunning(want int) {
	h.t.Helper()
	deadline := time.Now().Add(testWait)
	for h.running() != want {
		if time.Now().After(deadline) {
			h.t.Fatalf("%d sessions are running, want %d", h.running(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stream is a session's event stream.
type stream struct {
	t        *testing.T
	response *http.Response
	events   chan voice.ServerEvent
	name     string
}

func (h *harness) open(credential string, config *voice.ConfigUpdate) *stream {
	h.t.Helper()
	response := h.post(PathSessions, credential, openRequest{Session: config})
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" {
		h.t.Fatalf("opening a session returned HTTP %d %q", response.StatusCode, response.Header.Get("Content-Type"))
	}
	s := &stream{t: h.t, response: response, events: make(chan voice.ServerEvent, 256)}
	h.t.Cleanup(func() { response.Body.Close() })
	go func() {
		defer close(s.events)
		lines := bufio.NewScanner(response.Body)
		lines.Buffer(nil, maxRequestBytes)
		for lines.Scan() {
			data, found := strings.CutPrefix(lines.Text(), "data: ")
			if !found {
				continue
			}
			var event voice.ServerEvent
			if json.Unmarshal([]byte(data), &event) == nil {
				s.events <- event
			}
		}
	}()
	s.name = s.await(voice.ServerSessionReady).Session
	if s.name == "" {
		h.t.Fatal("the session has no name")
	}
	return s
}

func (s *stream) await(kind string) voice.ServerEvent {
	s.t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case event, open := <-s.events:
			if !open {
				s.t.Fatalf("the stream ended before %q", kind)
			}
			if event.Type == kind {
				return event
			}
		case <-deadline:
			s.t.Fatalf("no %q event arrived", kind)
		}
	}
}

func (h *harness) send(s *stream, credential string, seq int, events ...voice.ClientEvent) *http.Response {
	h.t.Helper()
	response := h.post(PathEvents, credential, eventsRequest{Session: s.name, Seq: seq, Events: events})
	h.t.Cleanup(func() { response.Body.Close() })
	return response
}

func played(response string, samples int) voice.ClientEvent {
	return voice.ClientEvent{Type: voice.ClientPlayback, Response: response, PlayedSamples: &samples, Started: true, Drained: true}
}

func TestSpokenTurnOverRequests(t *testing.T) {
	h := newHarness(t, 4)
	speed := 1.0
	s := h.open(firstKey, &voice.ConfigUpdate{Speed: &speed})

	if response := h.send(s, firstKey, 1, voice.ClientEvent{Type: voice.ClientAudio, Audio: make([]byte, 640)}); response.StatusCode != http.StatusNoContent {
		t.Fatalf("audio returned HTTP %d", response.StatusCode)
	}
	if response := h.send(s, secondKey, 2, voice.ClientEvent{Type: voice.ClientTurnEnd}); response.StatusCode != http.StatusNoContent {
		t.Fatalf("turn.end returned HTTP %d", response.StatusCode)
	}
	if said := s.await(voice.ServerTranscriptFinal); said.Text != heardWords {
		t.Fatalf("transcript %q", said.Text)
	}
	started := s.await(voice.ServerResponseStart)
	if audio := s.await(voice.ServerAudio); len(audio.Audio) != replyPCMLen {
		t.Fatalf("audio event carries %d bytes", len(audio.Audio))
	}
	end := s.await(voice.ServerAudioEnd)
	h.send(s, secondKey, 3, played(started.Response, *end.Samples))
	done := s.await(voice.ServerResponseDone)
	if done.Done.Status != voice.StatusCompleted || done.Done.TextHeard != replyWords {
		t.Fatalf("reply ended as %+v", done.Done)
	}
	history := s.await(voice.ServerHistory)
	if len(history.Messages) != 2 || *history.Messages[1].Content != replyWords {
		t.Fatalf("history %+v", history.Messages)
	}
	// The reply was made with the credential of the latest request.
	if used := h.services.used(); len(used) != 1 || used[0] != secondKey {
		t.Fatalf("credentials used upstream: %q", used)
	}

	s.response.Body.Close()
	h.awaitRunning(0)
	if response := h.send(s, secondKey, 4); response.StatusCode != http.StatusNotFound {
		t.Fatalf("a request for an ended session returned HTTP %d", response.StatusCode)
	}
}

func TestRequestsApplyOnceAndInOrder(t *testing.T) {
	h := newHarness(t, 4)
	s := h.open(firstKey, nil)
	for _, seq := range []int{2, 0} {
		response := h.send(s, firstKey, seq)
		var refused failure
		json.NewDecoder(response.Body).Decode(&refused)
		if response.StatusCode != http.StatusConflict || refused.Expected != 1 {
			t.Fatalf("seq %d returned HTTP %d expecting %d", seq, response.StatusCode, refused.Expected)
		}
	}
	text := voice.ClientEvent{Type: voice.ClientText, Text: "Hello"}
	if response := h.send(s, firstKey, 1, text); response.StatusCode != http.StatusNoContent {
		t.Fatalf("seq 1 returned HTTP %d", response.StatusCode)
	}
	if response := h.send(s, firstKey, 1, text); response.StatusCode != http.StatusConflict {
		t.Fatalf("a repeated request returned HTTP %d", response.StatusCode)
	}
	s.await(voice.ServerResponseStart)
	if used := h.services.used(); len(used) != 1 {
		t.Fatalf("the model was asked %d times", len(used))
	}
}

func TestRefusals(t *testing.T) {
	h := newHarness(t, 1)
	check := func(what string, response *http.Response, want int) {
		t.Helper()
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("%s returned HTTP %d, want %d", what, response.StatusCode, want)
		}
	}
	check("a session without a credential", h.post(PathSessions, "", openRequest{}), http.StatusUnauthorized)
	fast := 9.0
	check("a session with a bad setting", h.post(PathSessions, firstKey, openRequest{Session: &voice.ConfigUpdate{Speed: &fast}}), http.StatusBadRequest)
	check("a body that is not JSON", h.post(PathEvents, firstKey, "x"), http.StatusBadRequest)
	check("an unknown session", h.post(PathEvents, firstKey, eventsRequest{Session: "unknown", Seq: 1}), http.StatusNotFound)
	h.awaitRunning(0)
	h.open(firstKey, nil)
	check("a session beyond the limit", h.post(PathSessions, firstKey, openRequest{}), http.StatusServiceUnavailable)
}

func TestIdleSessionEnds(t *testing.T) {
	h := newHarness(t, 4)
	h.server.idle = 150 * time.Millisecond
	s := h.open(firstKey, nil)
	closing := s.await(voice.ServerError)
	if closing.Scope != scopeSession || closing.Message != reasonIdle {
		t.Fatalf("closing event %+v", closing)
	}
	h.awaitRunning(0)
}

func TestTypedTurnOverWebSocket(t *testing.T) {
	h := newHarness(t, 4)
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	defer cancel()
	socket, _, err := websocket.Dial(ctx, h.url+PathRealtime, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {firstKey}}})
	if err != nil {
		t.Fatal(err)
	}
	defer socket.CloseNow()
	socket.SetReadLimit(maxRequestBytes)
	send := func(event voice.ClientEvent) {
		data, _ := json.Marshal(event)
		if err := socket.Write(ctx, websocket.MessageText, data); err != nil {
			t.Fatal(err)
		}
	}
	await := func(kind string) voice.ServerEvent {
		t.Helper()
		for {
			_, data, err := socket.Read(ctx)
			if err != nil {
				t.Fatalf("no %q event arrived: %v", kind, err)
			}
			var event voice.ServerEvent
			json.Unmarshal(data, &event)
			if event.Type == kind {
				return event
			}
		}
	}
	await(voice.ServerSessionReady)
	send(voice.ClientEvent{Type: voice.ClientText, Text: "Hello"})
	started := await(voice.ServerResponseStart)
	end := await(voice.ServerAudioEnd)
	send(played(started.Response, *end.Samples))
	if done := await(voice.ServerResponseDone); done.Done.TextHeard != replyWords {
		t.Fatalf("reply ended as %+v", done.Done)
	}
	socket.Close(websocket.StatusNormalClosure, "")
	h.awaitRunning(0)
}

func TestQueueStopsAtItsLimit(t *testing.T) {
	q := newQueue(10)
	if !q.put(make([]byte, 6)) || q.put(make([]byte, 6)) {
		t.Fatal("the queue did not stop at its limit")
	}
	if q.put(make([]byte, 1)) {
		t.Fatal("a full queue took another event")
	}
	if events := q.take(); len(events) != 1 {
		t.Fatalf("the queue held %d events", len(events))
	}
}
