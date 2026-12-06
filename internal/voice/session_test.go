package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

const (
	// The stub voice speaks testSamplesPerRune samples for each rune.
	testSamplesPerRune = 100
	testWait           = 5 * time.Second
)

// stubUpstream stands in for the model services: transcripts and model turns
// are scripted, and speech is a constant tone as long as its text.
type stubUpstream struct {
	mu          sync.Mutex
	transcripts []string
	turns       []stubTurn
	requests    []ChatRequest
	spoken      []SpeechRequest
	// speechGate, when set, holds each sentence's audio back until it
	// receives.
	speechGate chan struct{}
}

type stubTurn struct {
	reasoning string
	text      string
	calls     []ToolCall
	finish    string
}

type stubTranscriber struct {
	up       *stubUpstream
	partial  func(string)
	appended int
}

func (u *stubUpstream) Transcribe(_ context.Context, _ string, partial func(string), state func(string, string)) Transcriber {
	state("ready", "")
	return &stubTranscriber{up: u, partial: partial}
}

func (t *stubTranscriber) Append(pcm []byte) { t.appended += len(pcm) }

func (t *stubTranscriber) Commit() <-chan Transcript {
	t.up.mu.Lock()
	text := ""
	if len(t.up.transcripts) > 0 {
		text, t.up.transcripts = t.up.transcripts[0], t.up.transcripts[1:]
	}
	t.up.mu.Unlock()
	t.partial(text)
	final := make(chan Transcript, 1)
	final <- Transcript{Text: text}
	return final
}

func (t *stubTranscriber) Close() {}

func (u *stubUpstream) Chat(ctx context.Context, request ChatRequest, delta func(ChatDelta)) (ChatResult, error) {
	u.mu.Lock()
	u.requests = append(u.requests, request)
	turn := u.turns[0]
	u.turns = u.turns[1:]
	u.mu.Unlock()
	if turn.reasoning != "" {
		delta(ChatDelta{Reasoning: turn.reasoning})
	}
	for _, word := range strings.SplitAfter(turn.text, " ") {
		if ctx.Err() != nil {
			return ChatResult{}, ctx.Err()
		}
		delta(ChatDelta{Text: word})
	}
	return ChatResult{ToolCalls: turn.calls, FinishReason: turn.finish, ReasoningTokens: utf8.RuneCountInString(turn.reasoning)}, nil
}

func (u *stubUpstream) Speak(ctx context.Context, request SpeechRequest, audio func([]byte)) error {
	u.mu.Lock()
	u.spoken = append(u.spoken, request)
	gate := u.speechGate
	u.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	pcm := make([]byte, 2*testSamplesPerRune*utf8.RuneCountInString(request.Text))
	for i := 0; i < len(pcm); i += 2 {
		binary.LittleEndian.PutUint16(pcm[i:], 1000)
	}
	half := len(pcm) / 4 * 2
	audio(pcm[:half])
	audio(pcm[half:])
	return nil
}

// client is the far end of a session: it records what the session sends.
type client struct {
	t       *testing.T
	session *Session
	mu      sync.Mutex
	events  []ServerEvent
	arrived chan struct{}
}

func newClient(t *testing.T, up *stubUpstream, initial *ConfigUpdate) *client {
	c := &client{t: t, arrived: make(chan struct{}, 1)}
	c.session = NewSession(t.Context(), up, func(event ServerEvent) {
		c.mu.Lock()
		c.events = append(c.events, event)
		c.mu.Unlock()
		select {
		case c.arrived <- struct{}{}:
		default:
		}
	})
	if err := c.session.Start(initial); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(c.session.Close)
	return c
}

// next waits for the count-th event of a type and returns it.
func (c *client) next(kind string, count int) ServerEvent {
	c.t.Helper()
	return c.wait(kind, count, "")
}

// wait returns the count-th event of a type, among those of a reply when one
// is named.
func (c *client) wait(kind string, count int, response string) ServerEvent {
	c.t.Helper()
	deadline := time.After(testWait)
	for {
		c.mu.Lock()
		seen := 0
		for _, event := range c.events {
			if event.Type == kind && (response == "" || event.Response == response) {
				if seen++; seen == count {
					c.mu.Unlock()
					return event
				}
			}
		}
		c.mu.Unlock()
		select {
		case <-c.arrived:
		case <-deadline:
			c.t.Fatalf("no %s event number %d of reply %q; got %v", kind, count, response, c.types())
		}
	}
}

func (c *client) types() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var types []string
	for _, event := range c.events {
		types = append(types, event.Type)
	}
	return types
}

func (c *client) count(kind string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(slices.Collect(func(yield func(ServerEvent) bool) {
		for _, event := range c.events {
			if event.Type == kind && !yield(event) {
				return
			}
		}
	}))
}

func (c *client) say(up *stubUpstream, words ...string) {
	up.mu.Lock()
	up.transcripts = append(up.transcripts, words...)
	up.mu.Unlock()
	for range words {
		c.session.Handle(ClientEvent{Type: ClientAudio, Audio: make([]byte, 640)})
		c.session.Handle(ClientEvent{Type: ClientSegmentEnd})
	}
	c.session.Handle(ClientEvent{Type: ClientTurnEnd})
}

// playAll reports that the client played the number-th reply to its end.
func (c *client) playAll(number int) ServerEvent {
	c.t.Helper()
	response := c.next(ServerResponseStart, number).Response
	end := c.wait(ServerAudioEnd, 1, response)
	c.session.Handle(ClientEvent{Type: ClientPlayback, Response: response, PlayedSamples: end.Samples, Started: true, Drained: true})
	return c.wait(ServerResponseDone, 1, response)
}

func content(messages []Message) []string {
	var out []string
	for _, message := range messages {
		entry := message.Role + ":" + deref(message.Content)
		for _, call := range message.ToolCalls {
			entry += "[" + call.Function.Name + "]"
		}
		out = append(out, entry)
	}
	return out
}

func (c *client) history() []string {
	return content(c.next(ServerHistory, c.count(ServerHistory)).Messages)
}

func TestSessionOpensWithReady(t *testing.T) {
	c := newClient(t, &stubUpstream{}, nil)
	c.next(ServerRecognizer, 1)
	c.mu.Lock()
	first := c.events[0].Type
	c.mu.Unlock()
	if first != ServerSessionReady {
		t.Fatalf("the session opened with %q, want %q", first, ServerSessionReady)
	}
}

func TestSpokenTurnIsAnsweredAndKeptAsHeard(t *testing.T) {
	up := &stubUpstream{turns: []stubTurn{{text: "It is sunny today. Bring a hat."}}}
	c := newClient(t, up, nil)
	c.say(up, "How is the", "weather?")

	if final := c.next(ServerTranscriptFinal, 1); final.Text != "How is the weather?" || final.Source != sourceSpoken {
		t.Fatalf("transcript %+v", final)
	}
	done := c.playAll(1).Done
	want := 2 * testSamplesPerRune * len("It is sunny today. Bring a hat.") / 2
	if done.Status != StatusCompleted || !done.HeardAll || done.TextHeard != "It is sunny today. Bring a hat." || done.AudioSamples != want-testSamplesPerRune {
		t.Fatalf("summary %+v, want %d samples less one space", done, want)
	}
	if got := c.history(); !slices.Equal(got, []string{"user:How is the weather?", "assistant:It is sunny today. Bring a hat."}) {
		t.Fatalf("history %q", got)
	}
	if request := up.requests[0]; request.MaxTokens != maxReplyTokens || request.Messages[0].Role != "system" || request.ReasoningEffort != DefaultReasoningEffort {
		t.Fatalf("model request %+v", request)
	}
	if spoken := up.spoken; len(spoken) != 2 || spoken[0].Text != "It is sunny today." || spoken[1].Text != "Bring a hat." {
		t.Fatalf("sentences sent to the voice: %+v", spoken)
	}
}

func TestInterruptedReplyKeepsOnlyWhatWasPlayed(t *testing.T) {
	up := &stubUpstream{turns: []stubTurn{{text: "First sentence here. Second one is longer than that."}, {text: "Sure."}}}
	c := newClient(t, up, nil)
	c.say(up, "Tell me")
	end := c.next(ServerAudioEnd, 1)
	// All of the first sentence and half of the second, which ends inside a
	// word.
	played := testSamplesPerRune*len("First sentence here.") + testSamplesPerRune*len("Second one is longer than that.")/2
	c.session.Handle(ClientEvent{Type: ClientResponseCancel, Response: end.Response, PlayedSamples: &played, Reason: reasonStop})

	done := c.next(ServerResponseDone, 1).Done
	if done.Status != StatusInterrupted || done.Reason != reasonStop || done.HeardAll || !done.HeardTextIsEstimate ||
		done.TextHeard != "First sentence here. Second one is..." || done.PlayedSamples != played {
		t.Fatalf("summary %+v", done)
	}
	if got := c.history(); !slices.Equal(got, []string{"user:Tell me", "assistant:First sentence here. Second one is..."}) {
		t.Fatalf("history %q", got)
	}
}

func TestReplyNobodyHeardLeavesTheTurnOpen(t *testing.T) {
	up := &stubUpstream{turns: []stubTurn{{text: "An answer nobody hears."}, {text: "The whole answer."}}, speechGate: make(chan struct{})}
	c := newClient(t, up, nil)
	c.say(up, "What is")
	start := c.next(ServerResponseStart, 1)
	none := 0
	c.session.Handle(ClientEvent{Type: ClientResponseCancel, Response: start.Response, PlayedSamples: &none, Reason: reasonBargeIn})
	if done := c.next(ServerResponseDone, 1).Done; done.TextHeard != "" || done.Status != StatusInterrupted || done.Reason != reasonBargeIn {
		t.Fatalf("summary %+v", done)
	}

	close(up.speechGate)
	c.say(up, "the capital of France?")
	if second := c.next(ServerResponseStart, 2); !second.Merged || second.Text != "What is the capital of France?" {
		t.Fatalf("second reply %+v", second)
	}
	c.playAll(2)
	if got := c.history(); !slices.Equal(got, []string{"user:What is the capital of France?", "assistant:The whole answer."}) {
		t.Fatalf("history %q", got)
	}
}

func TestClientRunsToolsAndTheirResultsAreKept(t *testing.T) {
	call := ToolCall{ID: "call_1", Type: "function", Function: ToolFunction{Name: "get_time", Arguments: `{"zone":"Asia/Tokyo"}`}}
	up := &stubUpstream{turns: []stubTurn{{calls: []ToolCall{call}}, {text: "It is nine in Tokyo."}}}
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"get_time"}}`)}
	c := newClient(t, up, &ConfigUpdate{Tools: &tools})
	c.say(up, "Time in Tokyo?")

	asked := c.next(ServerToolCall, 1)
	if asked.Call.Function != call.Function {
		t.Fatalf("tool call %+v", asked.Call)
	}
	c.session.Handle(ClientEvent{Type: ClientToolResult, Call: "call_1", Output: `{"time":"09:00"}`})
	done := c.playAll(1).Done
	if !slices.Equal(done.ToolCalls, []string{"get_time"}) || done.TextHeard != "It is nine in Tokyo." {
		t.Fatalf("summary %+v", done)
	}
	want := []string{"user:Time in Tokyo?", "assistant:[get_time]", `tool:{"time":"09:00"}`, "assistant:It is nine in Tokyo."}
	if got := c.history(); !slices.Equal(got, want) {
		t.Fatalf("history %q", got)
	}
	second := up.requests[1]
	if len(second.Tools) != 1 || !slices.Equal(content(second.Messages[1:]), want[:3]) {
		t.Fatalf("second model request %q", content(second.Messages))
	}
}

func TestToolTheClientWasAskedForStaysWhenTheReplyIsInterrupted(t *testing.T) {
	call := ToolCall{ID: "call_1", Type: "function", Function: ToolFunction{Name: "save_note", Arguments: `{}`}}
	up := &stubUpstream{turns: []stubTurn{{calls: []ToolCall{call}}}}
	c := newClient(t, up, nil)
	c.say(up, "Save a note")
	c.next(ServerToolCall, 1)
	none := 0
	c.session.Handle(ClientEvent{Type: ClientResponseCancel, Response: "r1", PlayedSamples: &none})

	c.next(ServerResponseDone, 1)
	if got := c.history(); !slices.Equal(got, []string{"user:Save a note", "assistant:[save_note]", "tool:" + toolInterrupted}) {
		t.Fatalf("history %q", got)
	}
}

func TestSpeedShortensAudioAndThinkingStaysOutOfHistory(t *testing.T) {
	up := &stubUpstream{turns: []stubTurn{{reasoning: "Work it out.", text: "Forty two is the answer to that."}}}
	speed, effort := 2.0, "high"
	c := newClient(t, up, &ConfigUpdate{Speed: &speed, ReasoningEffort: &effort})
	c.say(up, "Question")

	if thought := c.next(ServerResponseReasoning, 1); thought.Delta != "Work it out." {
		t.Fatalf("reasoning %+v", thought)
	}
	done := c.playAll(1).Done
	if want := testSamplesPerRune * len("Forty two is the answer to that.") / 2; done.AudioSamples != want || done.Speech[0].SourceSamples != 2*want {
		t.Fatalf("%d samples from %d, want %d", done.AudioSamples, done.Speech[0].SourceSamples, want)
	}
	if done.ReasoningTokens == 0 || up.requests[0].MaxTokens != maxReplyTokens+maxReasoningTokens || up.requests[0].ReasoningEffort != "high" {
		t.Fatalf("summary %+v, request %+v", done, up.requests[0])
	}
	if got := c.history(); !slices.Equal(got, []string{"user:Question", "assistant:Forty two is the answer to that."}) {
		t.Fatalf("history %q", got)
	}
}

func TestDiscardedSegmentAndEmptyTurn(t *testing.T) {
	up := &stubUpstream{transcripts: []string{"cough", ""}}
	c := newClient(t, up, nil)
	c.session.Handle(ClientEvent{Type: ClientAudio, Audio: make([]byte, 640)})
	c.session.Handle(ClientEvent{Type: ClientSegmentEnd, Discard: true})
	c.session.Handle(ClientEvent{Type: ClientTurnEnd})
	c.session.Handle(ClientEvent{Type: ClientAudio, Audio: make([]byte, 640)})
	c.session.Handle(ClientEvent{Type: ClientTurnEnd})

	if dropped := c.next(ServerTurnDropped, 1); dropped.Turn != 2 {
		t.Fatalf("dropped %+v", dropped)
	}
	if c.count(ServerResponseStart) != 0 || c.count(ServerTranscriptFinal) != 0 {
		t.Fatalf("a discarded sound or an empty transcript started a reply: %v", c.types())
	}
}

func TestTypedTurnAndClientConversation(t *testing.T) {
	earlier := "Earlier question"
	answer := "Earlier answer."
	messages := []Message{{Role: "user", Content: &earlier}, {Role: "assistant", Content: &answer}}
	up := &stubUpstream{turns: []stubTurn{{text: "Typed answer."}}}
	c := newClient(t, up, &ConfigUpdate{Messages: &messages})
	c.session.Handle(ClientEvent{Type: ClientText, Text: "  A typed question  "})

	if final := c.next(ServerTranscriptFinal, 1); final.Text != "A typed question" || final.Source != sourceTyped {
		t.Fatalf("transcript %+v", final)
	}
	c.playAll(1)
	want := []string{"user:Earlier question", "assistant:Earlier answer.", "user:A typed question", "assistant:Typed answer."}
	if got := c.history(); !slices.Equal(got, want) {
		t.Fatalf("history %q", got)
	}
}

func TestSettingsAreCheckedAndApplyToTheNextReply(t *testing.T) {
	up := &stubUpstream{turns: []stubTurn{{text: "Spoken by the other voice."}}}
	c := newClient(t, up, nil)
	fast, model := 9.0, "voxtral-tts"
	c.session.Handle(ClientEvent{Type: ClientSessionUpdate, Session: &ConfigUpdate{Speed: &fast}})
	if refused := c.next(ServerError, 1); refused.Scope != scopeConfig || !strings.Contains(refused.Message, "speed") {
		t.Fatalf("refusal %+v", refused)
	}
	c.session.Handle(ClientEvent{Type: ClientSessionUpdate, Session: &ConfigUpdate{SpeechModel: &model}})
	if updated := c.next(ServerSessionUpdated, 1).Config; updated.Speed != DefaultSpeed || updated.Voice != defaultVoices[model] {
		t.Fatalf("configuration %+v", updated)
	}
	c.say(up, "Hello")
	c.playAll(1)
	if spoken := up.spoken[0]; spoken.Model != model || spoken.Voice != defaultVoices[model] {
		t.Fatalf("speech request %+v", spoken)
	}
}
