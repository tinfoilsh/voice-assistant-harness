package voice

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tinfoilsh/voice-assistant-harness/internal/speech"
)

const (
	// A reply's tokens are bounded, and thinking counts against the bound,
	// so thinking gets its own allowance on top.
	maxReplyTokens     = 400
	maxReasoningTokens = 600
	maxToolRounds      = 4
	// speechLead is how far synthesis runs ahead of playback, so little is
	// wasted when a reply is interrupted.
	speechLead    = 12 * time.Second
	playbackPoll  = 100 * time.Millisecond
	playbackStall = 20 * time.Second
	// drainGrace is how long past a reply's remaining audio the session
	// waits to hear that playback finished.
	drainGrace = 4 * time.Second
	// stopWait is how long an interrupted reply waits for the client to say
	// where playback stopped.
	stopWait = 800 * time.Millisecond
	toolWait = 30 * time.Second
	// audibleLevel is the sample magnitude above which audio is not silence.
	audibleLevel  = 300
	sentenceQueue = 256

	statusRunning  = "running"
	statusStopping = "stopping"
	statusPassed   = "passed"

	toolInterrupted = `{"error":"the reply was interrupted before the tool returned"}`
	toolTimedOut    = `{"error":"the tool did not return in time"}`

	finishLength = "length"
)

var (
	errReplyRunning = errors.New("the conversation cannot be replaced while a reply is running")
	errNoDiarizer   = errors.New(noDiarizer)
)

// reply is the assistant's answer to a turn. Session.mu guards its fields
// below the channels.
type reply struct {
	id       string
	config   Config
	turn     int
	userText string
	merged   bool
	began    time.Time
	ctx      context.Context
	cancel   context.CancelFunc
	// finished closes once nothing works on the reply any more.
	finished  chan struct{}
	drained   chan struct{}
	drainOnce sync.Once
	stopped   chan int
	// decided closes with the gate's verdict; speak, probability and reason
	// are set before it. A reply that is not gated starts decided.
	decided     chan struct{}
	speak       bool
	probability *float64
	reason      string

	status          string
	rounds          []*round
	chunks          []*speech.Chunk
	audioSamples    int
	played          int
	onset           int
	playbackStarted bool
	waits           map[string]chan string
	reasoningTokens int
	timings         map[string]float64
	speech          []SpeechTiming
}

// round is one model turn of a reply: its text, and the tools it called.
type round struct {
	text     string
	calls    []ToolCall
	results  map[string]string
	finished bool
}

type sentence struct {
	round int
	text  string
}

func (r *reply) markLocked(name string) {
	if _, marked := r.timings[name]; !marked {
		r.timings[name] = r.sinceBegan()
	}
}

func (r *reply) sinceBegan() float64 {
	return float64(time.Since(r.began).Microseconds()) / 1000
}

func (s *Session) mark(r *reply, name string) {
	s.mu.Lock()
	r.markLocked(name)
	s.mu.Unlock()
}

// startReply answers the conversation with text added as the caller's turn.
// Speech that follows a reply the caller heard nothing of continues the turn
// that reply answered. With the gate on, a spoken turn's reply is produced at
// once and held until the gate's verdict; a typed turn is always answered.
func (s *Session) startReply(text string, turn int, speakers []int) {
	if !s.lockFlow(s.ctx) {
		return
	}
	defer s.unlockFlow()
	s.mu.Lock()
	current := s.reply
	s.mu.Unlock()
	if current != nil {
		s.interruptLocked(current, reasonNewTurn, nil)
	}
	s.mu.Lock()
	gated := s.config.Gate && turn > 0
	latest, separator := text, " "
	var input string
	if gated {
		input = gateInput(s.config.Name, s.config.GateContext, s.history, latest)
	}
	if s.config.Gate || s.config.Diarize {
		separator = unansweredSeparator
	}
	if s.config.Diarize {
		text = speakerLabel(speakers) + text
	}
	merged := len(s.history) > 0 && s.history[len(s.history)-1].Role == "user"
	if merged {
		last := &s.history[len(s.history)-1]
		joined := strings.TrimSpace(deref(last.Content) + separator + text)
		last.Content = &joined
		text = joined
	} else {
		s.history = append(s.history, Message{Role: "user", Content: &text})
	}
	s.replies++
	ctx, cancel := context.WithCancel(s.ctx)
	r := &reply{
		id: "r" + strconv.Itoa(s.replies), config: s.config, turn: turn, userText: text, merged: merged, began: time.Now(),
		ctx: ctx, cancel: cancel, finished: make(chan struct{}), drained: make(chan struct{}), stopped: make(chan int, 1),
		decided: make(chan struct{}), speak: !gated,
		status: statusRunning, onset: -1, waits: map[string]chan string{}, timings: map[string]float64{},
	}
	s.reply = r
	history := slices.Clone(s.history)
	s.mu.Unlock()
	if !gated {
		close(r.decided)
		s.announce(r)
	}
	s.emit(ServerEvent{Type: ServerHistory, Messages: history, Reason: "user turn"})
	if gated {
		s.tasks.Go(func() { s.gate(r, input, latest) })
	}
	s.tasks.Go(func() { s.run(r) })
}

// announce tells the client that a reply is on its way.
func (s *Session) announce(r *reply) {
	s.emit(ServerEvent{
		Type: ServerResponseStart, Response: r.id, Turn: r.turn, Text: r.userText, Merged: r.merged, Config: &r.config,
		Probability: r.probability, Reason: r.reason,
	})
}

func deref(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// run produces a reply and, unless it is interrupted, finishes it once the
// client has played it.
func (s *Session) run(r *reply) {
	defer close(r.finished)
	defer r.cancel()
	sentences := make(chan sentence, sentenceQueue)
	spoken := make(chan error, 1)
	go func() { spoken <- s.speak(r, sentences) }()
	failure := s.converse(r, sentences)
	close(sentences)
	if err := <-spoken; failure == nil {
		failure = err
	}
	if r.ctx.Err() != nil {
		return
	}
	if failure != nil {
		s.emit(ServerEvent{Type: ServerError, Scope: scopeResponse, Response: r.id, Message: failure.Error()})
	}
	s.mu.Lock()
	r.markLocked("audio_end")
	samples := r.audioSamples
	remaining := time.Duration(r.audioSamples-r.played) * time.Second / OutputSampleRate
	s.mu.Unlock()
	s.emit(ServerEvent{Type: ServerAudioEnd, Response: r.id, Samples: &samples})
	confirmed := true
	if samples > 0 {
		timeout := time.NewTimer(remaining + drainGrace)
		defer timeout.Stop()
		select {
		case <-r.drained:
		case <-timeout.C:
			confirmed = false
		case <-r.ctx.Done():
			return
		}
	}
	if !s.lockFlow(r.ctx) {
		return
	}
	defer s.unlockFlow()
	s.mu.Lock()
	running := r.status == statusRunning
	played := r.played
	s.mu.Unlock()
	if !running {
		return
	}
	status, reason := StatusCompleted, "played to the end"
	if failure != nil {
		status, reason = StatusError, failure.Error()
	}
	if confirmed {
		s.finish(r, status, reason, samples, "the client finished playback")
	} else {
		s.finish(r, status, reason, played, "last progress report (the end of playback was not confirmed)")
	}
}

// converse runs model turns until one calls no tool, passing each finished
// sentence on to be spoken. Nothing of a reply is shown, spoken or run as a
// tool before the reply is admitted.
func (s *Session) converse(r *reply, sentences chan<- sentence) error {
	instructions := r.config.Instructions
	if r.config.Gate {
		unlabeled := roomUnlabeled
		if r.config.Diarize {
			unlabeled = ""
		}
		instructions += "\n\n" + fmt.Sprintf(roomInstructions, r.config.Name, unlabeled)
	}
	if r.config.Diarize {
		instructions += "\n\n" + speakerInstructions
	}
	s.mu.Lock()
	messages := append([]Message{{Role: "system", Content: &instructions}}, s.history...)
	s.mu.Unlock()
	limit := maxReplyTokens
	if r.config.ReasoningEffort != reasoningOff {
		limit += maxReasoningTokens
	}
	for index := range maxToolRounds {
		current := &round{results: map[string]string{}}
		s.mu.Lock()
		r.rounds = append(r.rounds, current)
		r.markLocked(numbered("llm_request", index))
		s.mu.Unlock()
		var chunker speech.Chunker
		pass := func(chunks []string) error {
			for _, chunk := range chunks {
				s.mark(r, "first_sentence")
				select {
				case sentences <- sentence{round: index, text: chunk}:
				case <-r.ctx.Done():
					return r.ctx.Err()
				}
			}
			return nil
		}
		var passErr error
		result, err := s.up.Chat(r.ctx, ChatRequest{
			Model: r.config.Model, Messages: messages, Tools: r.config.Tools,
			ReasoningEffort: r.config.ReasoningEffort, MaxTokens: limit,
		}, func(delta ChatDelta) {
			if delta.Reasoning != "" {
				s.mark(r, "llm_first_reasoning")
			}
			if delta.Text != "" {
				s.mark(r, "llm_first_text")
			}
			if !r.admitted() {
				return
			}
			if delta.Reasoning != "" {
				s.emit(ServerEvent{Type: ServerResponseReasoning, Response: r.id, Delta: delta.Reasoning})
			}
			if delta.Text == "" || passErr != nil {
				return
			}
			s.mu.Lock()
			current.text += delta.Text
			s.mu.Unlock()
			s.emit(ServerEvent{Type: ServerResponseText, Response: r.id, Delta: delta.Text})
			passErr = pass(chunker.Feed(delta.Text))
		})
		if !r.admitted() {
			return r.ctx.Err()
		}
		if err == nil {
			err = passErr
		}
		if err != nil {
			return err
		}
		if err := pass(chunker.Flush()); err != nil {
			return err
		}
		s.mu.Lock()
		current.finished = true
		r.reasoningTokens += result.ReasoningTokens
		r.markLocked(numbered("llm_done", index))
		text := strings.TrimSpace(current.text)
		s.mu.Unlock()
		if len(result.ToolCalls) == 0 {
			if result.FinishReason == finishLength {
				message := fmt.Sprintf("the reply reached its limit of %d tokens and ends there", limit)
				if text == "" {
					message = fmt.Sprintf("the model used all %d tokens thinking and gave no reply; lower the reasoning effort", limit)
				}
				s.emit(ServerEvent{Type: ServerNotice, Response: r.id, Message: message})
			}
			return nil
		}
		results, err := s.callTools(r, current, result.ToolCalls)
		if err != nil {
			return err
		}
		s.mark(r, "first_tool_done")
		assistant := Message{Role: "assistant", ToolCalls: result.ToolCalls}
		if text != "" {
			assistant.Content = &text
		}
		messages = append(append(messages, assistant), results...)
	}
	return errors.New("the model kept calling tools; the reply ends here")
}

func numbered(name string, index int) string {
	if index == 0 {
		return name
	}
	return name + "_" + strconv.Itoa(index)
}

// callTools asks the client to run a round's tools and waits for each
// result. Once asked, the calls stay in the conversation: the client may have
// run them even if the reply is interrupted.
func (s *Session) callTools(r *reply, current *round, calls []ToolCall) ([]Message, error) {
	waits := make([]chan string, len(calls))
	s.mu.Lock()
	current.calls = calls
	for i, call := range calls {
		waits[i] = make(chan string, 1)
		r.waits[call.ID] = waits[i]
	}
	s.mu.Unlock()
	for _, call := range calls {
		s.emit(ServerEvent{Type: ServerToolCall, Response: r.id, Call: &call})
	}
	timeout := time.NewTimer(toolWait)
	defer timeout.Stop()
	results := make([]Message, 0, len(calls))
	for i, call := range calls {
		output := toolTimedOut
		select {
		case output = <-waits[i]:
		case <-timeout.C:
		case <-r.ctx.Done():
			return nil, r.ctx.Err()
		}
		s.mu.Lock()
		current.results[call.ID] = output
		s.mu.Unlock()
		results = append(results, Message{Role: "tool", ToolCallID: call.ID, Content: &output})
	}
	return results, nil
}

// speak synthesizes each sentence in turn and sends its audio on.
func (s *Session) speak(r *reply, sentences <-chan sentence) error {
	for next := range sentences {
		if err := s.speakSentence(r, next); err != nil {
			for range sentences {
			}
			return err
		}
	}
	return nil
}

func (s *Session) speakSentence(r *reply, next sentence) error {
	chunk := &speech.Chunk{Round: next.round, Text: next.text}
	s.mu.Lock()
	r.chunks = append(r.chunks, chunk)
	s.mu.Unlock()
	text := speech.Speakable(next.text)
	if !speech.HasSpeech(text) {
		s.mu.Lock()
		chunk.Complete = true
		s.mu.Unlock()
		return nil
	}
	if err := s.waitForPlayback(r); err != nil {
		return err
	}
	// The reply's first sentence is not held back for its level: it starts
	// from the gain the voice's last sentence ended with.
	voiceName := r.config.SpeechModel + "/" + r.config.Voice
	s.mu.Lock()
	r.markLocked("speech_first_request")
	gainDB := 0.0
	if s.leveled == voiceName {
		gainDB = s.levelDB
	}
	leveler := speech.NewLeveler(OutputSampleRate, len(r.speech) > 0, gainDB)
	s.mu.Unlock()
	timing := SpeechTiming{Characters: utf8.RuneCountInString(text), RequestMS: r.sinceBegan()}
	requested := time.Now()
	// At a speed other than 1 the audio is stretched here, so every count
	// kept for the reply is of the audio the client plays.
	var stretcher *speech.Stretcher
	if r.config.Speed != DefaultSpeed {
		stretcher = speech.NewStretcher(r.config.Speed, OutputSampleRate)
	}
	send := func(pcm []byte) {
		if stretcher != nil {
			pcm = stretcher.Feed(pcm)
		}
		s.sendAudio(r, chunk, pcm)
	}
	err := s.up.Speak(r.ctx, SpeechRequest{Model: r.config.SpeechModel, Voice: r.config.Voice, Text: text}, func(pcm []byte) {
		if timing.SourceSamples == 0 {
			timing.FirstPacketMS = msSince(requested)
			s.mark(r, "speech_first_packet")
		}
		timing.SourceSamples += len(pcm) / 2
		send(leveler.Feed(pcm))
	})
	if err == nil {
		send(leveler.Flush())
		if stretcher != nil {
			s.sendAudio(r, chunk, stretcher.Flush())
		}
	}
	s.mu.Lock()
	s.leveled, s.levelDB = voiceName, leveler.GainDB()
	s.mu.Unlock()
	s.mu.Lock()
	chunk.Complete = err == nil
	timing.DoneMS, timing.Samples = msSince(requested), chunk.Samples
	r.speech = append(r.speech, timing)
	s.mu.Unlock()
	return err
}

func msSince(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000
}

func (s *Session) sendAudio(r *reply, chunk *speech.Chunk, pcm []byte) {
	count := len(pcm) / 2
	if count == 0 {
		return
	}
	s.mu.Lock()
	first := r.audioSamples
	onset := -1
	if r.onset < 0 {
		for i := range count {
			if sample := int(int16(binary.LittleEndian.Uint16(pcm[2*i:]))); sample > audibleLevel || sample < -audibleLevel {
				onset = first + i
				r.onset = onset
				r.markLocked("speech_first_audible")
				break
			}
		}
	}
	chunk.Samples += count
	r.audioSamples += count
	s.mu.Unlock()
	if onset >= 0 {
		s.emit(ServerEvent{Type: ServerAudioOnset, Response: r.id, Sample: &onset})
	}
	s.emit(ServerEvent{Type: ServerAudio, Response: r.id, FirstSample: &first, Audio: pcm[:2*count]})
}

// waitForPlayback holds synthesis back while it is speechLead ahead of what
// the client has played.
func (s *Session) waitForPlayback(r *reply) error {
	lead := int(speechLead.Seconds() * OutputSampleRate)
	stalled := time.Now()
	last := -1
	for {
		s.mu.Lock()
		ahead, played := r.audioSamples-r.played, r.played
		s.mu.Unlock()
		if ahead <= lead {
			return nil
		}
		if played != last {
			stalled, last = time.Now(), played
		} else if time.Since(stalled) > playbackStall {
			return errors.New("the client is not playing the audio it was sent")
		}
		select {
		case <-time.After(playbackPoll):
		case <-r.ctx.Done():
			return r.ctx.Err()
		}
	}
}

// interrupt stops a reply. played is where the client says playback stopped;
// without it the client is asked.
func (s *Session) interrupt(r *reply, reason string, played *int) {
	if !s.lockFlow(s.ctx) {
		return
	}
	defer s.unlockFlow()
	s.interruptLocked(r, reason, played)
}

func (s *Session) interruptLocked(r *reply, reason string, played *int) {
	s.mu.Lock()
	if r.status != statusRunning {
		s.mu.Unlock()
		return
	}
	select {
	case <-r.decided:
	default:
		s.mu.Unlock()
		s.passLocked(r, passedNextTurn, nil)
		return
	}
	r.status = statusStopping
	s.mu.Unlock()
	r.cancel()
	position, source := 0, "the client reported its position with the request"
	if played != nil {
		position = *played
	} else {
		s.emit(ServerEvent{Type: ServerPlaybackStop, Response: r.id, Reason: reason})
		timeout := time.NewTimer(stopWait)
		defer timeout.Stop()
		select {
		case position = <-r.stopped:
			source = "the client acknowledged the stop"
		case <-timeout.C:
			s.mu.Lock()
			position = r.played
			s.mu.Unlock()
			source = "last progress report (the stop was not acknowledged)"
		case <-s.ctx.Done():
			return
		}
	}
	<-r.finished
	s.finish(r, StatusInterrupted, reason, position, source)
}

// samplesPerRune is how much audio a rune took in the sentences synthesized
// whole, for estimating the length of one that was cut short.
func samplesPerRune(chunks []*speech.Chunk) float64 {
	samples, runes := 0, 0
	for _, chunk := range chunks {
		if chunk.Complete && chunk.Samples > 0 {
			samples += chunk.Samples
			runes += utf8.RuneCountInString(chunk.Text)
		}
	}
	if runes == 0 {
		return speech.DefaultSamplesPerRune
	}
	return float64(samples) / float64(runes)
}

// finish records a reply in the conversation as the caller heard it: whole
// sentences that were played, the played part of a sentence that was cut,
// and every tool the client was asked to run.
func (s *Session) finish(r *reply, status, reason string, played int, source string) {
	s.mu.Lock()
	r.status = status
	played = max(0, min(played, r.audioSamples))
	perRune := samplesPerRune(r.chunks)
	var messages []Message
	var generated, heardParts, tools []string
	summary := &Summary{Status: status, Reason: reason, HeardAll: status == StatusCompleted, PositionSource: source,
		PlayedSamples: played, AudioSamples: r.audioSamples, Config: r.config, ReasoningTokens: r.reasoningTokens}
	offset := 0
	for index, current := range r.rounds {
		var chunks []speech.Chunk
		samples := 0
		for _, chunk := range r.chunks {
			if chunk.Round == index {
				chunks = append(chunks, *chunk)
				samples += chunk.Samples
			}
		}
		heard := speech.HeardText(chunks, played, offset, perRune)
		offset += samples
		text := strings.TrimSpace(current.text)
		if text != "" {
			generated = append(generated, text)
		}
		content := text
		if !current.finished || (!heard.Complete && text != "") {
			summary.HeardAll = false
			summary.HeardTextIsEstimate = summary.HeardTextIsEstimate || heard.Estimated
			content = ""
			if heard.Text != "" {
				content = heard.Text + "..."
			}
		}
		if content != "" {
			heardParts = append(heardParts, content)
		}
		switch {
		case len(current.calls) > 0:
			assistant := Message{Role: "assistant", ToolCalls: current.calls}
			if content != "" {
				assistant.Content = &content
			}
			messages = append(messages, assistant)
			for _, call := range current.calls {
				output, returned := current.results[call.ID]
				if !returned {
					output = toolInterrupted
				}
				messages = append(messages, Message{Role: "tool", ToolCallID: call.ID, Content: &output})
				tools = append(tools, call.Function.Name)
			}
		case content != "":
			messages = append(messages, Message{Role: "assistant", Content: &content})
		}
	}
	s.history = append(s.history, messages...)
	r.markLocked("finalized")
	summary.TextGenerated, summary.TextHeard = strings.Join(generated, " "), strings.Join(heardParts, " ")
	summary.ToolCalls = append([]string{}, tools...)
	if r.onset >= 0 {
		onset := r.onset
		summary.OnsetSample = &onset
	}
	summary.TimingsMS, summary.Speech = maps.Clone(r.timings), slices.Clone(r.speech)
	history := slices.Clone(s.history)
	s.mu.Unlock()
	s.emit(ServerEvent{Type: ServerHistory, Messages: history, Reason: "response " + status})
	s.emit(ServerEvent{Type: ServerResponseDone, Response: r.id, Done: summary})
}
