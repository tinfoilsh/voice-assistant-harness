package upstream

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tinfoilsh/voice-assistant-harness/internal/voice"
)

const (
	testCredential = "Bearer test-credential"
	testWait       = 5 * time.Second
)

func standIn(t *testing.T, handler http.HandlerFunc) voice.Upstream {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != testCredential {
			http.Error(w, "missing credential", http.StatusUnauthorized)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return Unverified(server.URL, server.Client()).For(func() string { return testCredential }, func() {})
}

func TestChatCollectsTextThinkingAndToolCalls(t *testing.T) {
	var sent chatBody
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != chatPath {
			http.NotFound(w, r)
			return
		}
		json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"choices":[{"delta":{"reasoning":"Let me "}}]}`,
			`{"choices":[{"delta":{"reasoning":"think."}}]}`,
			`{"choices":[{"delta":{"content":"Hello "}}]}`,
			`{"choices":[{"delta":{"content":"there."}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"look","arguments":"{\"q\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"x\"}"}},{"index":1,"function":{"name":"clock"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"completion_tokens_details":{"reasoning_tokens":7}}}`,
			sseDone,
		} {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
	})
	var text, thinking strings.Builder
	question := "Hi"
	result, err := up.Chat(context.Background(), voice.ChatRequest{
		Model: "gpt-oss-120b", Messages: []voice.Message{{Role: "user", Content: &question}}, ReasoningEffort: "low", MaxTokens: 50,
	}, func(delta voice.ChatDelta) {
		text.WriteString(delta.Text)
		thinking.WriteString(delta.Reasoning)
	})
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Hello there." || thinking.String() != "Let me think." {
		t.Fatalf("text %q, thinking %q", text.String(), thinking.String())
	}
	if result.FinishReason != "tool_calls" || result.ReasoningTokens != 7 || len(result.ToolCalls) != 2 {
		t.Fatalf("result %+v", result)
	}
	first, second := result.ToolCalls[0], result.ToolCalls[1]
	if first.ID != "call_a" || first.Function.Name != "look" || first.Function.Arguments != `{"q":"x"}` {
		t.Fatalf("first call %+v", first)
	}
	if second.ID == "" || second.Function.Name != "clock" || second.Function.Arguments != "{}" {
		t.Fatalf("second call %+v", second)
	}
	if !sent.Stream || sent.Model != "gpt-oss-120b" || sent.ReasoningEffort != "low" || sent.MaxTokens != 50 {
		t.Fatalf("request %+v", sent)
	}
}

func TestChatReportsARefusal(t *testing.T) {
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"no such model"}`, http.StatusBadRequest)
	})
	_, err := up.Chat(context.Background(), voice.ChatRequest{Model: "gpt-oss-120b"}, func(voice.ChatDelta) {})
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "no such model") {
		t.Fatalf("error %v", err)
	}
}

func TestChatReportsAnErrorEvent(t *testing.T) {
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"overloaded\"}}\n\n")
	})
	_, err := up.Chat(context.Background(), voice.ChatRequest{Model: "gpt-oss-120b"}, func(voice.ChatDelta) {})
	if err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("error %v", err)
	}
}

func TestSpeakDeliversWholeSamples(t *testing.T) {
	audio := make([]byte, 4000)
	for index := range audio {
		audio[index] = byte(index)
	}
	var sent speechBody
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != speechPath {
			http.NotFound(w, r)
			return
		}
		json.NewDecoder(r.Body).Decode(&sent)
		w.Header().Set("Content-Type", speechMediaType)
		// Odd-sized writes split samples across reads.
		for rest := audio; len(rest) > 0; {
			size := min(333, len(rest))
			w.Write(rest[:size])
			w.(http.Flusher).Flush()
			rest = rest[size:]
		}
	})
	var received []byte
	err := up.Speak(context.Background(), voice.SpeechRequest{Model: "qwen3-tts", Voice: "serena", Text: "Hello."}, func(pcm []byte) {
		if len(pcm)%2 != 0 {
			t.Errorf("a call received %d bytes", len(pcm))
		}
		received = append(received, pcm...)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received, audio) {
		t.Fatalf("received %d bytes of %d, or in another order", len(received), len(audio))
	}
	if sent.Input != "Hello." || sent.Voice != "serena" || sent.ResponseFormat != "pcm" || sent.StreamFormat != "audio" {
		t.Fatalf("request %+v", sent)
	}
}

func TestSpeakRejectsAnotherFormat(t *testing.T) {
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Write([]byte("ID3"))
	})
	err := up.Speak(context.Background(), voice.SpeechRequest{Model: "qwen3-tts", Text: "Hello."}, func([]byte) {
		t.Error("audio in another format was passed on")
	})
	if err == nil || !strings.Contains(err.Error(), "audio/mpeg") {
		t.Fatalf("error %v", err)
	}
}

func TestDecideReturnsTheProbability(t *testing.T) {
	var sent decisionBody
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != decisionPath {
			http.NotFound(w, r)
			return
		}
		json.NewDecoder(r.Body).Decode(&sent)
		fmt.Fprintf(w, `{"model":"decision-medium","answers":[{"type":"predicate","name":%q,"probability":0.25}]}`, sent.Questions[0].Name)
	})
	probability, err := up.Decide(context.Background(), voice.DecisionRequest{Model: "decision-medium", Input: "A line.", Question: "Is it a line?"})
	if err != nil || probability != 0.25 {
		t.Fatalf("probability %v, error %v", probability, err)
	}
	if sent.Model != "decision-medium" || sent.Input != "A line." || len(sent.Questions) != 1 || sent.Questions[0].Type != decisionPredicate || sent.Questions[0].Instructions != "Is it a line?" {
		t.Fatalf("request %+v", sent)
	}
}

func TestDecideRejectsAnAnswerWithoutAProbability(t *testing.T) {
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"answers":[{"type":"choice","name":"question","choice":"yes"}]}`))
	})
	if _, err := up.Decide(context.Background(), voice.DecisionRequest{Model: "decision-medium"}); err == nil || !strings.Contains(err.Error(), "probability") {
		t.Fatalf("error %v", err)
	}
}

// recognizer stands in for the realtime service: it answers every commit with
// the number of audio bytes it received for that segment.
type recognizer struct {
	mu          sync.Mutex
	connections int
	// dropFirst closes the first connection when its first commit arrives.
	dropFirst bool
}

func (s *recognizer) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != realtimePath || r.URL.Query().Get("intent") != "transcription" || r.URL.Query().Get("model") != "voxtral-mini-4b-realtime" {
		http.NotFound(w, r)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{realtimeSubprotocol}})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	if conn.Subprotocol() != realtimeSubprotocol {
		conn.Close(websocket.StatusPolicyViolation, "subprotocol")
		return
	}
	s.mu.Lock()
	s.connections++
	drop := s.dropFirst && s.connections == 1
	s.mu.Unlock()
	ctx := r.Context()
	configured, received := false, 0
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var event struct {
			Type  string `json:"type"`
			Audio []byte `json:"audio"`
		}
		json.Unmarshal(data, &event)
		switch event.Type {
		case eventSessionUpdate:
			configured = true
		case eventAppend:
			received += len(event.Audio)
			conn.Write(ctx, websocket.MessageText, []byte(`{"type":"`+eventDelta+`","delta":"…"}`))
		case eventCommit:
			if drop {
				return
			}
			reply, _ := json.Marshal(map[string]any{"type": eventCompleted, "transcript": fmt.Sprintf("configured=%v bytes=%d", configured, received)})
			conn.Write(ctx, websocket.MessageText, reply)
			received = 0
		}
	}
}

type states struct {
	mu   sync.Mutex
	seen []string
	next chan string
}

func newStates() *states { return &states{next: make(chan string, 64)} }

func (s *states) report(state, detail string) {
	s.mu.Lock()
	s.seen = append(s.seen, state)
	s.mu.Unlock()
	s.next <- state
}

func (s *states) await(t *testing.T, state string) {
	t.Helper()
	deadline := time.After(testWait)
	for {
		select {
		case seen := <-s.next:
			if seen == state {
				return
			}
		case <-deadline:
			t.Fatalf("the recognizer never reported %q", state)
		}
	}
}

func final(t *testing.T, result <-chan voice.Transcript) voice.Transcript {
	t.Helper()
	select {
	case transcript := <-result:
		return transcript
	case <-time.After(testWait):
		t.Fatal("no transcript arrived")
		return voice.Transcript{}
	}
}

func TestTranscriberSendsSegmentsInOrder(t *testing.T) {
	service := &recognizer{}
	up := standIn(t, service.serve)
	seen, partials := newStates(), make(chan string, 64)
	transcriber := up.Transcribe(context.Background(), "voxtral-mini-4b-realtime", func(delta string) { partials <- delta }, seen.report)
	defer transcriber.Close()

	if empty := final(t, transcriber.Commit()); empty.Text != "" || empty.Err != nil {
		t.Fatalf("a commit without audio returned %+v", empty)
	}
	transcriber.Append(make([]byte, 320))
	transcriber.Append(make([]byte, 320))
	first := transcriber.Commit()
	transcriber.Append(make([]byte, 100))
	second := transcriber.Commit()
	if got := final(t, first); got.Err != nil || got.Text != "configured=true bytes=640" {
		t.Fatalf("first segment %+v", got)
	}
	if got := final(t, second); got.Err != nil || got.Text != "configured=true bytes=100" {
		t.Fatalf("second segment %+v", got)
	}
	select {
	case <-partials:
	case <-time.After(testWait):
		t.Fatal("no partial transcript arrived")
	}
}

func TestTranscriberFailsTheSegmentAndReconnects(t *testing.T) {
	service := &recognizer{dropFirst: true}
	up := standIn(t, service.serve)
	seen := newStates()
	transcriber := up.Transcribe(context.Background(), "voxtral-mini-4b-realtime", func(string) {}, seen.report)
	defer transcriber.Close()

	seen.await(t, StateReady)
	transcriber.Append(make([]byte, 320))
	if lost := final(t, transcriber.Commit()); lost.Err == nil {
		t.Fatalf("the segment on the dropped connection returned %+v", lost)
	}
	seen.await(t, StateError)
	seen.await(t, StateReady)
	transcriber.Append(make([]byte, 200))
	if got := final(t, transcriber.Commit()); got.Err != nil || got.Text != "configured=true bytes=200" {
		t.Fatalf("segment after reconnecting %+v", got)
	}
}

func TestTranscriberReportsARefusedConnection(t *testing.T) {
	up := standIn(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		http.Error(w, "no", http.StatusForbidden)
	})
	seen := newStates()
	transcriber := up.Transcribe(context.Background(), "voxtral-mini-4b-realtime", func(string) {}, seen.report)
	seen.await(t, StateError)
	transcriber.Close()
}

func TestTranscriberBoundsQueuedAudio(t *testing.T) {
	queue := &transcriber{wake: make(chan struct{}, 1)}
	chunk := make([]byte, maxQueuedAudio/4)
	for range 6 {
		queue.Append(chunk)
	}
	if len(queue.queue) != 4 || queue.queued != maxQueuedAudio {
		t.Fatalf("the queue holds %d chunks and %d bytes", len(queue.queue), queue.queued)
	}
}

func TestRefusedCredentialIsReported(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unknown key", http.StatusUnauthorized)
	}))
	t.Cleanup(server.Close)
	refusals := make(chan struct{}, 8)
	services := Unverified(server.URL, server.Client()).For(func() string { return testCredential }, func() { refusals <- struct{}{} })

	if _, err := services.Chat(t.Context(), voice.ChatRequest{Model: "gpt-oss-120b"}, func(voice.ChatDelta) {}); err == nil {
		t.Fatal("a refused chat returned no error")
	}
	if err := services.Speak(t.Context(), voice.SpeechRequest{Text: "Hello."}, func([]byte) {}); err == nil {
		t.Fatal("a refused sentence returned no error")
	}
	recognizer := services.Transcribe(t.Context(), "recognizer", func(string) {}, func(string, string) {})
	defer recognizer.Close()
	for range 3 {
		select {
		case <-refusals:
		case <-time.After(5 * time.Second):
			t.Fatal("a refusal was not reported")
		}
	}
}

// listenerReadAhead is how much audio beyond a frame the stand-in diarization
// service needs before it answers for the frame, unless it is told otherwise.
const listenerReadAhead = voice.InputSampleRate / 5

// listener stands in for the diarization service. The value of a frame's
// first sample names its speaker, and 0 is silence.
type listener struct {
	mu          sync.Mutex
	connections int
	credentials []string
	// dropFirst closes the first connection once it has answered for a frame.
	dropFirst bool
	// readAhead replaces listenerReadAhead when set.
	readAhead int
}

func (l *listener) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != diarizationPath || r.Header.Get(modelHeader) != diarizationModel {
		http.NotFound(w, r)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	l.mu.Lock()
	l.connections++
	l.credentials = append(l.credentials, r.Header.Get("Authorization"))
	drop := l.dropFirst && l.connections == 1
	readAhead := cmp.Or(l.readAhead, listenerReadAhead)
	l.mu.Unlock()
	ctx := r.Context()
	conn.Write(ctx, websocket.MessageText, []byte(`{"type":"`+eventReady+`"}`))
	var samples []int16
	answered := 0
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if kind != websocket.MessageBinary {
			continue
		}
		for index := 0; index+1 < len(data); index += 2 {
			samples = append(samples, int16(binary.LittleEndian.Uint16(data[index:])))
		}
		var rows [][]int
		for (answered+1)*frameSamples+readAhead <= len(samples) {
			row := make([]int, 8)
			if speaker := samples[answered*frameSamples]; speaker > 0 {
				row[speaker-1] = 100
			}
			rows = append(rows, row)
			answered++
		}
		if len(rows) > 0 {
			event, _ := json.Marshal(map[string]any{"type": eventActivity, "probabilities": rows})
			conn.Write(ctx, websocket.MessageText, event)
			if drop {
				return
			}
		}
	}
}

func listening(t *testing.T, service *listener) voice.Upstream {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(service.serve))
	t.Cleanup(server.Close)
	router := Unverified("http://router.invalid", http.DefaultClient).WithDiarizer(server.URL + "/")
	return router.For(func() string { return testCredential }, func() {})
}

// voiced is PCM in which a speaker talks for some hundredths of a second.
func voiced(speaker int16, hundredths int) []byte {
	pcm := make([]byte, 2*frameSamples*hundredths)
	for index := 0; index < len(pcm); index += 2 {
		binary.LittleEndian.PutUint16(pcm[index:], uint16(speaker))
	}
	return pcm
}

func heard(t *testing.T, result <-chan voice.Voices) voice.Voices {
	t.Helper()
	select {
	case voices := <-result:
		return voices
	case <-time.After(testWait):
		t.Fatal("the stretch was never answered")
		return voice.Voices{}
	}
}

// spoke reports whether the speakers spoke for these hundredths of a second.
func spoke(voices voice.Voices, hundredths ...int) bool {
	if voices.Err != nil || len(voices.Seconds) < len(hundredths) {
		return false
	}
	for speaker, seconds := range voices.Seconds {
		want := 0
		if speaker < len(hundredths) {
			want = hundredths[speaker]
		}
		if math.Abs(seconds-float64(want)/100) > 1e-6 {
			return false
		}
	}
	return true
}

func TestDiarizerTimesEachSpeakerOfAStretch(t *testing.T) {
	service := &listener{}
	up := listening(t, service)
	seen := newStates()
	diarizer := up.Diarize(context.Background(), seen.report)
	defer diarizer.Close()

	if empty := heard(t, diarizer.Commit()); empty.Err != nil || len(empty.Seconds) != 0 {
		t.Fatalf("a commit without audio returned %+v", empty)
	}
	diarizer.Append(voiced(1, 60))
	diarizer.Append(voiced(1, 40))
	first := diarizer.Commit()
	diarizer.Append(voiced(2, 50))
	diarizer.Append(voiced(1, 25))
	second := diarizer.Commit()
	if voices := heard(t, first); !spoke(voices, 100) {
		t.Fatalf("first stretch %+v", voices)
	}
	if voices := heard(t, second); !spoke(voices, 25, 50) {
		t.Fatalf("second stretch %+v", voices)
	}
	if len(service.credentials) != 1 || service.credentials[0] != "" {
		t.Fatalf("the diarization service received the caller's credential: %q", service.credentials)
	}
}

func TestDiarizerKeepsTheNextStretchOutOfAnAnswer(t *testing.T) {
	// The service answers so late that one event holds the end of a stretch
	// and the start of the next.
	up := listening(t, &listener{readAhead: voice.InputSampleRate / 2})
	diarizer := up.Diarize(context.Background(), newStates().report)
	defer diarizer.Close()

	diarizer.Append(voiced(1, 100))
	first := diarizer.Commit()
	diarizer.Append(voiced(2, 80))
	if voices := heard(t, first); !spoke(voices, 100) {
		t.Fatalf("first stretch %+v", voices)
	}
}

func TestDiarizerFailsTheStretchAndReconnects(t *testing.T) {
	service := &listener{dropFirst: true}
	up := listening(t, service)
	seen := newStates()
	diarizer := up.Diarize(context.Background(), seen.report)
	defer diarizer.Close()

	seen.await(t, StateReady)
	diarizer.Append(voiced(1, 100))
	if lost := heard(t, diarizer.Commit()); lost.Err == nil {
		t.Fatalf("a stretch on a dropped connection returned %+v", lost)
	}
	seen.await(t, StateError)
	seen.await(t, StateReady)
	diarizer.Append(voiced(2, 30))
	if voices := heard(t, diarizer.Commit()); !spoke(voices, 0, 30) {
		t.Fatalf("after reconnecting: %+v", voices)
	}
}

func TestDiarizeWithoutAServiceReturnsNone(t *testing.T) {
	up := Unverified("http://router.invalid", http.DefaultClient).For(func() string { return testCredential }, func() {})
	if diarizer := up.Diarize(context.Background(), func(string, string) {}); diarizer != nil {
		t.Fatalf("a router without a diarization service returned %T", diarizer)
	}
}
