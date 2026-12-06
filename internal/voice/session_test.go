package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
	// decide stands in for the gate's model.
	decide    func(ctx context.Context, request DecisionRequest) (float64, error)
	decisions []DecisionRequest
	// speechGate, when set, holds each sentence's audio back until it
	// receives.
	speechGate chan struct{}
	// voices is the diarizer's answer for each stretch, in order; a stretch
	// beyond them gets none. Without it the service has no diarizer.
	voices   []Voices
	diarizer *stubDiarizer
}

type stubDiarizer struct {
	up       *stubUpstream
	appended int
	closed   bool
}

func (u *stubUpstream) Diarize(_ context.Context, state func(string, string)) Diarizer {
	if u.voices == nil {
		return nil
	}
	state("ready", "")
	u.diarizer = &stubDiarizer{up: u}
	return u.diarizer
}

func (d *stubDiarizer) Append(pcm []byte) { d.appended += len(pcm) }

func (d *stubDiarizer) Commit() <-chan Voices {
	result := make(chan Voices, 1)
	d.up.mu.Lock()
	if len(d.up.voices) > 0 {
		result <- d.up.voices[0]
		d.up.voices = d.up.voices[1:]
	}
	d.up.mu.Unlock()
	return result
}

func (d *stubDiarizer) Close() { d.closed = true }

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

func (u *stubUpstream) Decide(ctx context.Context, request DecisionRequest) (float64, error) {
	u.mu.Lock()
	u.decisions = append(u.decisions, request)
	u.mu.Unlock()
	return u.decide(ctx, request)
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

const (
	testAddressed = 0.9
	testSideTalk  = 0.1
)

// byName is a gate that finds a turn meant for the assistant when the turn
// names it.
func byName(_ context.Context, request DecisionRequest) (float64, error) {
	if strings.Contains(request.Input, gateLatest+DefaultName) {
		return testAddressed, nil
	}
	return testSideTalk, nil
}

func gated() *ConfigUpdate {
	on := true
	return &ConfigUpdate{Gate: &on}
}

func TestGateLeavesSideTalkUnansweredAndInTheConversation(t *testing.T) {
	up := &stubUpstream{decide: byName, turns: []stubTurn{{text: "Nobody asked me."}, {text: "It is noon."}, {text: "Typed answer."}}}
	c := newClient(t, up, gated())
	c.say(up, "Did you lock the door?")

	passed := c.next(ServerTurnPassed, 1)
	if passed.Turn != 1 || passed.Reason != passedNotAddressed || passed.Probability == nil || *passed.Probability != testSideTalk {
		t.Fatalf("passed turn %+v", passed)
	}
	if c.count(ServerResponseStart)+c.count(ServerResponseText) != 0 || len(up.spoken) != 0 {
		t.Fatalf("a reply to side talk was shown or spoken: %v, %+v", c.types(), up.spoken)
	}
	if got := c.history(); !slices.Equal(got, []string{"user:Did you lock the door?"}) {
		t.Fatalf("history %q", got)
	}

	c.say(up, DefaultName+", what time is it?")
	c.playAll(1)
	if start := c.next(ServerResponseStart, 1); start.Turn != 2 || !start.Merged || start.Probability == nil || *start.Probability != testAddressed {
		t.Fatalf("reply start %+v", start)
	}
	want := []string{"user:Did you lock the door?\n" + DefaultName + ", what time is it?", "assistant:It is noon."}
	if got := c.history(); !slices.Equal(got, want) {
		t.Fatalf("history %q", got)
	}
	if input := up.decisions[1].Input; !strings.HasSuffix(input, "\nDid you lock the door?\n"+gateLatest+DefaultName+", what time is it?") {
		t.Fatalf("the gate read %q", input)
	}
	if instructions := deref(up.requests[1].Messages[0].Content); !strings.Contains(instructions, DefaultName) {
		t.Fatalf("the reply model was not told its name: %q", instructions)
	}

	c.session.Handle(ClientEvent{Type: ClientText, Text: "A typed question"})
	c.playAll(2)
	if len(up.decisions) != 2 {
		t.Fatalf("the gate judged a typed turn: %+v", up.decisions)
	}
}

func TestGateHoldsAReplyUntilItsVerdict(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		verdict := make(chan float64)
		call := ToolCall{ID: "call_1", Type: "function", Function: ToolFunction{Name: "save_note", Arguments: "{}"}}
		up := &stubUpstream{turns: []stubTurn{{reasoning: "Noon.", text: "It is noon."}, {calls: []ToolCall{call}}}}
		up.decide = func(ctx context.Context, _ DecisionRequest) (float64, error) {
			select {
			case probability := <-verdict:
				return probability, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		c := newClient(t, up, gated())
		shown := func() int {
			return c.count(ServerResponseStart) + c.count(ServerResponseReasoning) + c.count(ServerResponseText) + c.count(ServerToolCall)
		}

		c.say(up, "What time is it?")
		synctest.Wait()
		if len(up.requests) != 1 || shown() != 0 || len(up.spoken) != 0 {
			t.Fatalf("before the verdict: %d model requests, events %v, speech %+v", len(up.requests), c.types(), up.spoken)
		}
		verdict <- testAddressed
		if done := c.playAll(1).Done; done.TextHeard != "It is noon." || done.TimingsMS["gate_done"] > done.TimingsMS["first_sentence"] {
			t.Fatalf("summary %+v", done)
		}

		before := shown()
		c.say(up, "Write that down, Sam.")
		synctest.Wait()
		if len(up.requests) != 2 || shown() != before {
			t.Fatalf("before the verdict: %d model requests, events %v", len(up.requests), c.types())
		}
		verdict <- testSideTalk
		c.next(ServerTurnPassed, 1)
		want := []string{"user:What time is it?", "assistant:It is noon.", "user:Write that down, Sam."}
		if got := c.history(); shown() != before || !slices.Equal(got, want) {
			t.Fatalf("a passed turn left a trace: events %v, history %q", c.types(), got)
		}
	})
}

func TestGateWithoutAVerdictAnswersOnlyWhenNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		up := &stubUpstream{turns: []stubTurn{{text: "Unheard."}, {text: "Unheard."}, {text: "It is noon."}}}
		up.decide = func(ctx context.Context, _ DecisionRequest) (float64, error) {
			<-ctx.Done()
			return 0, ctx.Err()
		}
		c := newClient(t, up, gated())

		c.say(up, "What time is it?")
		if passed := c.next(ServerTurnPassed, 1); passed.Reason != passedLate || passed.Probability != nil {
			t.Fatalf("passed turn %+v", passed)
		}

		c.say(up, "Is it late?")
		synctest.Wait()
		c.say(up, DefaultName+", what time is it?")
		if passed := c.next(ServerTurnPassed, 2); passed.Turn != 2 || passed.Reason != passedNextTurn {
			t.Fatalf("passed turn %+v", passed)
		}
		c.playAll(1)
		if start := c.next(ServerResponseStart, 1); start.Turn != 3 || start.Reason != spokeNamed+passedLate || start.Probability != nil {
			t.Fatalf("reply start %+v", start)
		}
	})
}

func TestGateReadsAsManyEarlierLinesAsItsContext(t *testing.T) {
	up := &stubUpstream{decide: byName, turns: []stubTurn{{text: "Unheard."}, {text: "Unheard."}, {text: "Unheard."}}}
	on, lines := true, 1
	c := newClient(t, up, &ConfigUpdate{Gate: &on, GateContext: &lines})
	for number, line := range []string{"First line.", "Second line.", "Third line."} {
		c.say(up, line)
		c.next(ServerTurnPassed, number+1)
	}
	want := fmt.Sprintf(gateHeader, DefaultName) + "\nSecond line.\n" + gateLatest + "Third line."
	if input := up.decisions[2].Input; input != want {
		t.Fatalf("the gate read %q, want %q", input, want)
	}
}

func TestGateSettingsAreChecked(t *testing.T) {
	c := newClient(t, &stubUpstream{}, nil)
	if config := c.next(ServerSessionReady, 1).Config; config.Gate || config.GateModel != DefaultGateModel || config.GateThreshold != DefaultGateThreshold ||
		config.GateContext != DefaultGateContext || config.Name != DefaultName {
		t.Fatalf("configuration %+v", config)
	}
	zero, name, lines := 0.0, "", maxGateContext+1
	for field, update := range map[string]*ConfigUpdate{"gate_threshold": {GateThreshold: &zero}, "gate_context": {GateContext: &lines}, "name": {Name: &name}} {
		c.session.Handle(ClientEvent{Type: ClientSessionUpdate, Session: update})
		if refused := c.next(ServerError, c.count(ServerError)); refused.Scope != scopeConfig || !strings.Contains(refused.Message, field) {
			t.Fatalf("refusal of %s: %+v", field, refused)
		}
	}
}

func diarized() *ConfigUpdate {
	on := true
	return &ConfigUpdate{Diarize: &on}
}

func TestDiarizedTurnsNameTheirSpeakers(t *testing.T) {
	up := &stubUpstream{
		turns: []stubTurn{{text: "Hello."}, {text: "Noon."}, {text: "Typed answer."}},
		voices: []Voices{
			{Seconds: []float64{0, 2}},
			// One turn in two stretches: the first speaker for 1.2 s, the
			// second for 0.9 s, and a third too briefly to be named.
			{Seconds: []float64{1, 0, 0.2}}, {Seconds: []float64{0.2, 0.9}},
		},
	}
	c := newClient(t, up, diarized())
	c.say(up, "Hello there.")
	c.playAll(1)
	if final := c.next(ServerTranscriptFinal, 1); final.Text != "Hello there." || !slices.Equal(final.Speakers, []int{2}) {
		t.Fatalf("first turn %+v", final)
	}
	c.say(up, "What time is it?", "About noon?")
	c.playAll(2)
	if final := c.next(ServerTranscriptFinal, 2); !slices.Equal(final.Speakers, []int{1, 2}) {
		t.Fatalf("second turn %+v", final)
	}
	c.session.Handle(ClientEvent{Type: ClientText, Text: "A typed question"})
	c.playAll(3)

	want := []string{
		"user:Speaker 2: Hello there.", "assistant:Hello.",
		"user:Speakers 1 and 2: What time is it? About noon?", "assistant:Noon.",
		"user:A typed question", "assistant:Typed answer.",
	}
	if got := c.history(); !slices.Equal(got, want) {
		t.Fatalf("history %q", got)
	}
	if instructions := deref(up.requests[0].Messages[0].Content); !strings.HasSuffix(instructions, speakerInstructions) {
		t.Fatalf("the reply model was not told about the labels: %q", instructions)
	}
	if heard := up.diarizer.appended; heard != 3*640 {
		t.Fatalf("the diarizer got %d bytes of the three stretches", heard)
	}

	off := false
	c.session.Handle(ClientEvent{Type: ClientSessionUpdate, Session: &ConfigUpdate{Diarize: &off}})
	if updated := c.next(ServerSessionUpdated, 1); updated.Config.Diarize || !up.diarizer.closed {
		t.Fatalf("switched off: config %+v, diarizer closed %v", updated.Config, up.diarizer.closed)
	}
}

func TestATurnWaitsOnlyBrieflyForItsSpeakers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		up := &stubUpstream{turns: []stubTurn{{text: "Hello."}}, voices: []Voices{}}
		c := newClient(t, up, diarized())
		began := time.Now()
		c.say(up, "Hello there.")
		synctest.Wait()
		if c.count(ServerTranscriptFinal) != 0 {
			t.Fatal("the turn did not wait for its speakers")
		}
		final := c.next(ServerTranscriptFinal, 1)
		if waited := time.Since(began); waited != speakerWait || final.Speakers != nil {
			t.Fatalf("after %v: %+v", waited, final)
		}
		c.playAll(1)
		if got := c.history(); !slices.Equal(got, []string{"user:Hello there.", "assistant:Hello."}) {
			t.Fatalf("history %q", got)
		}
	})
}

func TestDiarizeNeedsADiarizer(t *testing.T) {
	up := &stubUpstream{turns: []stubTurn{{text: "Hello."}}}
	c := newClient(t, up, diarized())
	if ready := c.next(ServerSessionReady, 1); ready.Config.Diarize {
		t.Fatalf("a session without a diarizer opened with %+v", ready.Config)
	}
	if failed := c.next(ServerError, 1); failed.Scope != scopeDiarizer || failed.Message != noDiarizer {
		t.Fatalf("error %+v", failed)
	}
	c.session.Handle(ClientEvent{Type: ClientSessionUpdate, Session: diarized()})
	if failed := c.next(ServerError, 2); failed.Scope != scopeConfig || failed.Message != noDiarizer || c.count(ServerSessionUpdated) != 0 {
		t.Fatalf("error %+v, events %v", failed, c.types())
	}
	c.say(up, "Hello there.")
	c.playAll(1)
	if got := c.history(); !slices.Equal(got, []string{"user:Hello there.", "assistant:Hello."}) {
		t.Fatalf("history %q", got)
	}
}

func TestGateReadsLinesWithoutTheirSpeakers(t *testing.T) {
	up := &stubUpstream{
		decide: byName, turns: []stubTurn{{text: "Unheard."}, {text: "It is noon."}},
		voices: []Voices{{Seconds: []float64{1}}, {Seconds: []float64{0.4, 1.5}}},
	}
	on := true
	c := newClient(t, up, &ConfigUpdate{Gate: &on, Diarize: &on})
	c.say(up, "Did you lock the door?")
	c.next(ServerTurnPassed, 1)
	c.say(up, DefaultName+", what time is it?")
	c.playAll(1)

	want := []string{"user:Speaker 1: Did you lock the door?\nSpeakers 2 and 1: " + DefaultName + ", what time is it?", "assistant:It is noon."}
	if got := c.history(); !slices.Equal(got, want) {
		t.Fatalf("history %q", got)
	}
	if input := up.decisions[1].Input; !strings.HasSuffix(input, "\nDid you lock the door?\n"+gateLatest+DefaultName+", what time is it?") {
		t.Fatalf("the gate read %q", input)
	}
	instructions := deref(up.requests[1].Messages[0].Content)
	if strings.Contains(instructions, roomUnlabeled) || !strings.HasSuffix(instructions, speakerInstructions) {
		t.Fatalf("instructions %q", instructions)
	}
}

func TestSpeakerLabelsAreTakenOffAgain(t *testing.T) {
	for _, speakers := range [][]int{{1}, {2, 1}, {3, 1, 12}} {
		line := speakerLabel(speakers) + "Speaker 9: said the sign."
		if got := speakerPrefix.ReplaceAllString(line, ""); got != "Speaker 9: said the sign." {
			t.Errorf("speakers %v: %q became %q", speakers, line, got)
		}
	}
	if plain := "Speakers of the house: order."; speakerPrefix.MatchString(plain) || speakerLabel(nil) != "" {
		t.Errorf("a line without a label was taken for one, or no speakers got a label")
	}
}
