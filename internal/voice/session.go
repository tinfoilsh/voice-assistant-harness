package voice

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// transcriptWait is how long a turn waits for a segment's transcript.
	transcriptWait = 8 * time.Second

	scopeProtocol   = "protocol"
	scopeConfig     = "config"
	scopeRecognizer = "recognizer"
	scopeDiarizer   = "diarizer"
	scopeResponse   = "response"

	sourceSpoken = "spoken"
	sourceTyped  = "typed"

	reasonNewTurn = "new_turn"
	reasonStop    = "stop"
	reasonBargeIn = "barge_in"
	reasonClient  = "client"
)

// Session is one caller's conversation.
type Session struct {
	up   Upstream
	emit func(ServerEvent)
	ctx  context.Context
	stop context.CancelFunc
	// flow is held while a reply starts, is interrupted or is finished, so
	// those happen one at a time.
	flow  chan struct{}
	tasks sync.WaitGroup

	mu         sync.Mutex
	config     Config
	history    []Message
	recognizer Transcriber
	// diarizer is set while the configuration asks for speakers.
	diarizer Diarizer
	turn     *turn
	turns    int
	// owners holds the turn of each segment whose transcript is pending,
	// oldest first: the recognizer answers in order.
	owners  []*turn
	reply   *reply
	replies int
	// leveled is the voice whose last sentence ended at the gain levelDB.
	leveled string
	levelDB float64
}

// turn is what a caller says before the assistant answers.
type turn struct {
	id       int
	open     bool // a segment is under way
	segments []*segment
	texts    []string
	partial  string
}

// segment is a stretch of speech whose transcript is pending.
type segment struct {
	done chan struct{}
	text string
	err  error
	// voices receives who spoke in the stretch; nil without a diarizer.
	voices <-chan Voices
}

// NewSession starts a conversation. emit receives every event for the client
// and must not block.
func NewSession(ctx context.Context, up Upstream, emit func(ServerEvent)) *Session {
	ctx, stop := context.WithCancel(ctx)
	s := &Session{up: up, emit: emit, ctx: ctx, stop: stop, flow: make(chan struct{}, 1), config: DefaultConfig()}
	return s
}

// Start applies the configuration the session opens with and connects the
// recognizer.
func (s *Session) Start(initial *ConfigUpdate) error {
	config, err := s.config.with(initial)
	if err != nil {
		return err
	}
	if initial != nil && initial.Messages != nil {
		if err := validMessages(*initial.Messages); err != nil {
			return err
		}
		s.history = slices.Clone(*initial.Messages)
	}
	if config.Diarize {
		s.diarizer = s.up.Diarize(s.ctx, s.diarizerState)
		config.Diarize = s.diarizer != nil
	}
	s.config = config
	s.emit(ServerEvent{Type: ServerSessionReady, Config: &config})
	if initial != nil && initial.Diarize != nil && *initial.Diarize && !config.Diarize {
		s.fail(scopeDiarizer, noDiarizer)
	}
	s.recognizer = s.up.Transcribe(s.ctx, config.Transcriber, s.partial, s.recognizerState)
	return nil
}

// Close ends the conversation and drops everything it held.
func (s *Session) Close() {
	s.stop()
	s.mu.Lock()
	recognizer, diarizer := s.recognizer, s.diarizer
	s.mu.Unlock()
	if recognizer != nil {
		recognizer.Close()
	}
	if diarizer != nil {
		diarizer.Close()
	}
	s.tasks.Wait()
	s.mu.Lock()
	s.history, s.turn, s.owners, s.reply = nil, nil, nil, nil
	s.mu.Unlock()
}

// Handle acts on one event from the client. Events are handled in the order
// the client sent them.
func (s *Session) Handle(event ClientEvent) {
	switch event.Type {
	case ClientSessionUpdate:
		s.update(event.Session)
	case ClientAudio:
		s.audio(event.Audio)
	case ClientSegmentEnd:
		s.endSegment(!event.Discard)
	case ClientTurnEnd:
		s.endTurn()
	case ClientText:
		s.text(event.Text)
	case ClientResponseCancel:
		s.cancel(event)
	case ClientPlayback:
		s.playback(event)
	case ClientToolResult:
		s.toolResult(event)
	default:
		s.fail(scopeProtocol, "unknown event type")
	}
}

func (s *Session) fail(scope, message string) {
	s.emit(ServerEvent{Type: ServerError, Scope: scope, Message: message})
}

func (s *Session) update(update *ConfigUpdate) {
	if update == nil {
		s.fail(scopeConfig, "session.update needs a session object")
		return
	}
	s.mu.Lock()
	config, err := s.config.with(update)
	if err == nil && update.Messages != nil {
		if err = validMessages(*update.Messages); err == nil && s.reply != nil && s.reply.status == statusRunning {
			err = errReplyRunning
		}
	}
	var diarizer, closing Diarizer
	if err == nil && config.Diarize != s.config.Diarize {
		if closing = s.diarizer; config.Diarize {
			if diarizer = s.up.Diarize(s.ctx, s.diarizerState); diarizer == nil {
				err = errNoDiarizer
			}
		}
	}
	if err != nil {
		s.mu.Unlock()
		s.fail(scopeConfig, err.Error())
		return
	}
	if config.Diarize != s.config.Diarize {
		s.diarizer = diarizer
	}
	reconnect := config.Transcriber != s.config.Transcriber
	s.config = config
	var history []Message
	if update.Messages != nil {
		s.history = slices.Clone(*update.Messages)
		history = slices.Clone(s.history)
	}
	var previous Transcriber
	if reconnect {
		previous = s.recognizer
		s.recognizer = s.up.Transcribe(s.ctx, config.Transcriber, s.partial, s.recognizerState)
	}
	s.mu.Unlock()
	if previous != nil {
		previous.Close()
	}
	if closing != nil {
		closing.Close()
	}
	s.emit(ServerEvent{Type: ServerSessionUpdated, Config: &config})
	if update.Messages != nil {
		s.emit(ServerEvent{Type: ServerHistory, Messages: history, Reason: "set by the client"})
	}
}

// audio adds speech to the segment under way, opening a turn and a segment
// as needed.
func (s *Session) audio(pcm []byte) {
	if len(pcm) == 0 || len(pcm)%2 != 0 {
		s.fail(scopeProtocol, "audio must be whole 16-bit samples")
		return
	}
	s.mu.Lock()
	if s.turn == nil {
		s.turns++
		s.turn = &turn{id: s.turns}
	}
	if !s.turn.open {
		s.turn.open = true
		s.owners = append(s.owners, s.turn)
	}
	recognizer, diarizer := s.recognizer, s.diarizer
	s.mu.Unlock()
	recognizer.Append(pcm)
	if diarizer != nil {
		diarizer.Append(pcm)
	}
}

// endSegment sends the segment under way to be transcribed. A segment that is
// not kept is still committed, so the recognizer starts the next one empty.
func (s *Session) endSegment(keep bool) {
	s.mu.Lock()
	t := s.turn
	if t == nil || !t.open {
		s.mu.Unlock()
		return
	}
	t.open = false
	pending := &segment{done: make(chan struct{})}
	if keep {
		t.segments = append(t.segments, pending)
	} else if len(t.segments) == 0 {
		s.turn = nil
	}
	recognizer, diarizer := s.recognizer, s.diarizer
	s.mu.Unlock()
	final := recognizer.Commit()
	if diarizer != nil {
		pending.voices = diarizer.Commit()
	}
	s.tasks.Go(func() {
		select {
		case transcript := <-final:
			pending.text, pending.err = strings.TrimSpace(transcript.Text), transcript.Err
		case <-s.ctx.Done():
			pending.err = s.ctx.Err()
		}
		s.mu.Lock()
		if len(s.owners) > 0 {
			owner := s.owners[0]
			s.owners = s.owners[1:]
			owner.partial = ""
			if keep && pending.err == nil && pending.text != "" {
				owner.texts = append(owner.texts, pending.text)
			}
		}
		s.mu.Unlock()
		close(pending.done)
	})
}

// endTurn answers what the caller said since the last reply began.
func (s *Session) endTurn() {
	s.endSegment(true)
	s.mu.Lock()
	t := s.turn
	s.turn = nil
	s.mu.Unlock()
	if t == nil || len(t.segments) == 0 {
		return
	}
	s.tasks.Go(func() { s.finishTurn(t) })
}

func (s *Session) finishTurn(t *turn) {
	var texts []string
	for _, pending := range t.segments {
		timeout := time.NewTimer(transcriptWait)
		select {
		case <-pending.done:
			timeout.Stop()
		case <-timeout.C:
			s.emit(ServerEvent{Type: ServerError, Scope: scopeRecognizer, Turn: t.id, Message: "no transcript in time; the turn was dropped"})
			return
		case <-s.ctx.Done():
			timeout.Stop()
			return
		}
		if pending.err != nil {
			s.emit(ServerEvent{Type: ServerError, Scope: scopeRecognizer, Turn: t.id, Message: pending.err.Error() + "; the turn was dropped"})
			return
		}
		if pending.text != "" {
			texts = append(texts, pending.text)
		}
	}
	text := strings.Join(texts, " ")
	if text == "" {
		s.emit(ServerEvent{Type: ServerTurnDropped, Turn: t.id, Reason: "no words recognized"})
		return
	}
	speakers := s.speakers(t)
	s.emit(ServerEvent{Type: ServerTranscriptFinal, Turn: t.id, Text: text, Source: sourceSpoken, Speakers: speakers})
	s.startReply(text, t.id, speakers)
}

// speakers returns who spoke in a turn, as far as the diarizer says within
// speakerWait.
func (s *Session) speakers(t *turn) []int {
	timeout := time.NewTimer(speakerWait)
	defer timeout.Stop()
	var stretches []Voices
	for _, pending := range t.segments {
		if pending.voices == nil {
			continue
		}
		select {
		case voices := <-pending.voices:
			if voices.Err == nil {
				stretches = append(stretches, voices)
			}
		case <-timeout.C:
			return heardSpeakers(stretches)
		case <-s.ctx.Done():
			return nil
		}
	}
	return heardSpeakers(stretches)
}

func (s *Session) text(text string) {
	text = strings.TrimSpace(text)
	if text == "" || utf8.RuneCountInString(text) > MaxTextRunes {
		s.fail(scopeProtocol, "text must hold 1 to 2000 characters")
		return
	}
	s.emit(ServerEvent{Type: ServerTranscriptFinal, Text: text, Source: sourceTyped})
	s.tasks.Go(func() { s.startReply(text, 0, nil) })
}

// partial shows the words of the oldest segment still being transcribed.
func (s *Session) partial(delta string) {
	s.mu.Lock()
	if len(s.owners) == 0 {
		s.mu.Unlock()
		return
	}
	t := s.owners[0]
	t.partial += delta
	text := strings.TrimSpace(strings.Join(append(slices.Clone(t.texts), strings.TrimSpace(t.partial)), " "))
	id := t.id
	s.mu.Unlock()
	s.emit(ServerEvent{Type: ServerTranscriptPartial, Turn: id, Text: text})
}

func (s *Session) recognizerState(state, detail string) {
	s.emit(ServerEvent{Type: ServerRecognizer, State: state, Message: detail})
}

func (s *Session) diarizerState(state, detail string) {
	s.emit(ServerEvent{Type: ServerDiarizer, State: state, Message: detail})
}

func (s *Session) cancel(event ClientEvent) {
	s.mu.Lock()
	r := s.reply
	s.mu.Unlock()
	if r == nil || r.id != event.Response {
		return
	}
	reason := reasonClient
	if event.Reason == reasonStop || event.Reason == reasonBargeIn {
		reason = event.Reason
	}
	s.tasks.Go(func() { s.interrupt(r, reason, event.PlayedSamples) })
}

func (s *Session) playback(event ClientEvent) {
	s.mu.Lock()
	r := s.reply
	if r == nil || r.id != event.Response {
		s.mu.Unlock()
		return
	}
	if event.PlayedSamples != nil {
		r.played = max(r.played, min(*event.PlayedSamples, r.audioSamples))
	}
	if event.Started && !r.playbackStarted {
		r.playbackStarted = true
		r.markLocked("playback_started")
	}
	played := r.played
	s.mu.Unlock()
	if event.Drained {
		r.drainOnce.Do(func() { close(r.drained) })
	}
	if event.Stopped {
		select {
		case r.stopped <- played:
		default:
		}
	}
}

func (s *Session) toolResult(event ClientEvent) {
	s.mu.Lock()
	var wait chan string
	if s.reply != nil {
		wait = s.reply.waits[event.Call]
	}
	s.mu.Unlock()
	if wait == nil {
		return
	}
	select {
	case wait <- event.Output:
	default:
	}
}

// lockFlow takes the flow lock unless ctx ends first.
func (s *Session) lockFlow(ctx context.Context) bool {
	select {
	case s.flow <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Session) unlockFlow() { <-s.flow }
