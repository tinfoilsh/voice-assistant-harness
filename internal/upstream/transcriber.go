package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/tinfoilsh/voice-harness/internal/voice"
)

const (
	realtimePath        = "/v1/realtime"
	realtimeSubprotocol = "realtime"
	// maxRealtimeEvent bounds one event from the recognizer.
	maxRealtimeEvent = 4 << 20
	// maxQueuedAudio bounds the audio held for a recognizer that is slow or
	// reconnecting: two minutes of speech.
	maxQueuedAudio   = 120 * voice.InputSampleRate * 2
	realtimeConnect  = 10 * time.Second
	realtimePing     = 15 * time.Second
	reconnectFirst   = 500 * time.Millisecond
	reconnectLongest = 8 * time.Second

	StateConnecting = "connecting"
	StateReady      = "ready"
	StateError      = "error"

	eventSessionUpdate = "session.update"
	eventAppend        = "input_audio_buffer.append"
	eventCommit        = "input_audio_buffer.commit"
	eventDelta         = "conversation.item.input_audio_transcription.delta"
	eventCompleted     = "conversation.item.input_audio_transcription.completed"
	eventError         = "error"
)

// transcriber keeps one realtime connection for a session, reconnecting when
// it drops. Audio and commits queued for a connection that dropped are lost
// with it, and their segments fail.
type transcriber struct {
	caller  *caller
	model   string
	partial func(string)
	state   func(string, string)
	stop    context.CancelFunc
	stopped chan struct{}

	mu sync.Mutex
	// queue holds what is yet to be sent, queued the bytes of audio in it;
	// wake signals that it grew.
	queue  []command
	queued int
	wake   chan struct{}
	// waiting holds the commits sent and not yet answered, oldest first.
	waiting  []chan voice.Transcript
	buffered bool
}

// command is audio to append, or the end of a segment when commit is set.
type command struct {
	audio  []byte
	commit chan voice.Transcript
}

type realtimeEvent struct {
	Type       string          `json:"type"`
	Delta      string          `json:"delta"`
	Transcript string          `json:"transcript"`
	Error      json.RawMessage `json:"error"`
}

func (c *caller) Transcribe(ctx context.Context, model string, partial func(string), state func(string, string)) voice.Transcriber {
	ctx, stop := context.WithCancel(ctx)
	t := &transcriber{caller: c, model: model, partial: partial, state: state, stop: stop, stopped: make(chan struct{}), wake: make(chan struct{}, 1)}
	go t.run(ctx)
	return t
}

// Append queues audio for the segment under way. Audio beyond what the queue
// may hold is dropped.
func (t *transcriber) Append(pcm []byte) {
	t.mu.Lock()
	if t.queued+len(pcm) > maxQueuedAudio {
		t.mu.Unlock()
		return
	}
	t.buffered = true
	t.queue = append(t.queue, command{audio: pcm})
	t.queued += len(pcm)
	t.mu.Unlock()
	t.signal()
}

func (t *transcriber) Commit() <-chan voice.Transcript {
	final := make(chan voice.Transcript, 1)
	t.mu.Lock()
	if !t.buffered {
		t.mu.Unlock()
		final <- voice.Transcript{}
		return final
	}
	t.buffered = false
	t.queue = append(t.queue, command{commit: final})
	t.mu.Unlock()
	t.signal()
	return final
}

func (t *transcriber) Close() {
	t.stop()
	<-t.stopped
}

func (t *transcriber) signal() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

func (t *transcriber) run(ctx context.Context) {
	defer close(t.stopped)
	delay := reconnectFirst
	for {
		t.state(StateConnecting, "")
		began := time.Now()
		reason := t.connect(ctx, func() {
			t.state(StateReady, fmt.Sprintf("connected in %d ms", time.Since(began).Milliseconds()))
			delay = reconnectFirst
		})
		t.fail(reason)
		if ctx.Err() != nil {
			return
		}
		t.state(StateError, fmt.Sprintf("%s; retrying in %v", reason, delay))
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		delay = min(2*delay, reconnectLongest)
	}
}

// connect serves one connection and returns why it ended.
func (t *transcriber) connect(ctx context.Context, ready func()) string {
	query := url.Values{"intent": {"transcription"}, "model": {t.model}}
	dialing, cancel := context.WithTimeout(ctx, realtimeConnect)
	headers, err := t.caller.shown(dialing)
	if err != nil {
		cancel()
		return err.Error()
	}
	conn, response, err := websocket.Dial(dialing, t.caller.service.base+realtimePath+"?"+query.Encode(), &websocket.DialOptions{
		HTTPClient:   t.caller.service.client,
		HTTPHeader:   headers,
		Subprotocols: []string{realtimeSubprotocol},
	})
	cancel()
	if response != nil {
		t.caller.routed(response)
	}
	if err != nil {
		if response != nil {
			return fmt.Sprintf("the recognizer refused the connection: HTTP %d", response.StatusCode)
		}
		return "the recognizer could not be reached"
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxRealtimeEvent)
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	if err := t.write(ctx, conn, map[string]any{"type": eventSessionUpdate, "session": map[string]any{
		"type":  "transcription",
		"audio": map[string]any{"input": map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": voice.InputSampleRate}}},
	}}); err != nil {
		return "the recognizer closed the connection"
	}
	ready()
	go func() {
		defer cancel()
		t.send(ctx, conn)
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if status := websocket.CloseStatus(err); status != -1 {
				return fmt.Sprintf("the recognizer closed the connection (code %d)", status)
			}
			return "the recognizer connection dropped"
		}
		var event realtimeEvent
		if json.Unmarshal(data, &event) != nil {
			continue
		}
		switch event.Type {
		case eventDelta:
			t.partial(event.Delta)
		case eventCompleted:
			t.answer(voice.Transcript{Text: event.Transcript})
		case eventError:
			detail := fmt.Sprintf("the recognizer failed: %.*s", errorDetailBytes, event.Error)
			if !t.answer(voice.Transcript{Err: errors.New(detail)}) {
				t.state(StateReady, detail)
			}
		}
	}
}

// send writes queued audio and commits, and keeps the connection alive.
func (t *transcriber) send(ctx context.Context, conn *websocket.Conn) {
	ping := time.NewTicker(realtimePing)
	defer ping.Stop()
	for {
		t.mu.Lock()
		queue := t.queue
		t.queue, t.queued = nil, 0
		t.mu.Unlock()
		for _, next := range queue {
			var err error
			if next.commit == nil {
				err = t.write(ctx, conn, map[string]any{"type": eventAppend, "audio": next.audio})
			} else {
				t.mu.Lock()
				t.waiting = append(t.waiting, next.commit)
				t.mu.Unlock()
				err = t.write(ctx, conn, map[string]any{"type": eventCommit})
			}
			if err != nil {
				return
			}
		}
		select {
		case <-t.wake:
		case <-ping.C:
			if conn.Ping(ctx) != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (t *transcriber) write(ctx context.Context, conn *websocket.Conn, event map[string]any) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, data)
}

// answer gives the oldest waiting commit its transcript, and reports whether
// one was waiting.
func (t *transcriber) answer(transcript voice.Transcript) bool {
	t.mu.Lock()
	if len(t.waiting) == 0 {
		t.mu.Unlock()
		return false
	}
	final := t.waiting[0]
	t.waiting = t.waiting[1:]
	t.mu.Unlock()
	final <- transcript
	return true
}

// fail ends every segment that was sent or queued on a connection that is
// gone.
func (t *transcriber) fail(reason string) {
	t.mu.Lock()
	pending := t.waiting
	for _, next := range t.queue {
		if next.commit != nil {
			pending = append(pending, next.commit)
		}
	}
	t.waiting, t.queue, t.queued, t.buffered = nil, nil, 0, false
	t.mu.Unlock()
	for _, final := range pending {
		final <- voice.Transcript{Err: errors.New(reason)}
	}
}
