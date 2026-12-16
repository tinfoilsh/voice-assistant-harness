package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/tinfoilsh/voice-harness/internal/voice"
)

const (
	diarizationPath = "/v1/audio/diarization"
	// maxDiarizationEvent bounds one event from the diarizer.
	maxDiarizationEvent = 1 << 20
	// maxQueuedSpeech bounds the audio held for a diarizer that is slow or
	// reconnecting: thirty seconds of speech.
	maxQueuedSpeech = 30 * voice.InputSampleRate * 2
	// The service ends a connection that sends nothing for a quarter of an
	// hour, and forgets its speakers. Audio now and then keeps it.
	keepAliveEvery = 5 * time.Minute
	// windowSamples is how far the model's analysis window reaches beyond the
	// audio that a step labels.
	windowSamples = voice.InputSampleRate * 25 / 1000
	// frameSamples is the audio one row of an activity event covers.
	frameSamples = int(voice.VoiceFrame * voice.InputSampleRate / time.Second)
	// speakingFrom is the probability, in percent, from which a speaker
	// counts as speaking in a frame.
	speakingFrom = 50
	// maxStep and maxLatency bound what the service may announce: the audio
	// it labels at a time, of which twice as much is kept to send again, and
	// the audio it needs before it labels.
	maxStep    = 10 * time.Second
	maxLatency = 30 * time.Second
	// maxVoices bounds the speakers a row of an activity event may tell
	// apart, well under what a frame's int8 can name.
	maxVoices = 32

	eventReady    = "ready"
	eventActivity = "activity"
)

// diarizer keeps one connection to the diarization service for a session,
// reconnecting when it drops. A new connection numbers its speakers anew, and
// the stretches sent or queued on a connection that dropped fail with it.
//
// The service gets the session's audio and no silence in its place: the model
// tells speakers apart worse after audio that is quieter than the room.
type diarizer struct {
	caller  *caller
	model   string
	state   func(string, string)
	stop    context.CancelFunc
	stopped chan struct{}

	mu sync.Mutex
	// queue holds what is yet to be sent, queued the bytes of audio in it;
	// wake signals that it grew.
	queue    []stretchCommand
	queued   int
	wake     chan struct{}
	buffered bool
	// sent counts the samples written on the connection and labelled the
	// frames the service has answered for.
	sent, labelled int
	// heldBack is the most audio the service leaves unlabelled until more
	// arrives, and step the audio it labels at a time.
	heldBack, step int
	// recent is the end of the audio written, one step of it.
	recent []byte
	// open is the stretch being sent; waiting holds the stretches that ended
	// and are not answered for in full, oldest first.
	open    *stretch
	waiting []*stretch
}

// stretchCommand is audio to send, or the end of a stretch when commit is set.
type stretchCommand struct {
	audio  []byte
	commit chan voice.Voices
}

// stretch is speech between two samples of a connection.
type stretch struct {
	from, to int
	seconds  []float64
	// frames is who was heard most likely in each frame labelled so far.
	frames []int8
	result chan voice.Voices
}

type diarizationEvent struct {
	Type string `json:"type"`
	// Latency and Step are the seconds of audio the model needs for a step
	// and labels in it.
	Latency       float64         `json:"latency"`
	Step          float64         `json:"step"`
	Probabilities [][]int         `json:"probabilities"`
	Error         json.RawMessage `json:"error"`
}

func (c *caller) Diarize(ctx context.Context, model string, state func(string, string)) voice.Diarizer {
	ctx, stop := context.WithCancel(ctx)
	d := &diarizer{caller: c, model: model, state: state, stop: stop, stopped: make(chan struct{}), wake: make(chan struct{}, 1)}
	go d.run(ctx)
	return d
}

// Append queues audio for the stretch under way. Audio beyond what the queue
// may hold is dropped.
func (d *diarizer) Append(pcm []byte) {
	d.mu.Lock()
	if d.queued+len(pcm) > maxQueuedSpeech {
		d.mu.Unlock()
		return
	}
	d.buffered = true
	d.queue = append(d.queue, stretchCommand{audio: pcm})
	d.queued += len(pcm)
	d.mu.Unlock()
	d.signal()
}

func (d *diarizer) Commit() <-chan voice.Voices {
	result := make(chan voice.Voices, 1)
	d.mu.Lock()
	if !d.buffered {
		d.mu.Unlock()
		result <- voice.Voices{}
		return result
	}
	d.buffered = false
	d.queue = append(d.queue, stretchCommand{commit: result})
	d.mu.Unlock()
	d.signal()
	return result
}

func (d *diarizer) Close() {
	d.stop()
	<-d.stopped
}

func (d *diarizer) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *diarizer) run(ctx context.Context) {
	defer close(d.stopped)
	delay := reconnectFirst
	for {
		d.state(StateConnecting, "")
		began := time.Now()
		reason := d.connect(ctx, func() {
			d.state(StateReady, fmt.Sprintf("connected in %d ms", time.Since(began).Milliseconds()))
			delay = reconnectFirst
		})
		d.fail(reason)
		if ctx.Err() != nil {
			return
		}
		d.state(StateError, fmt.Sprintf("%s; retrying in %v", reason, delay))
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
		delay = min(2*delay, reconnectLongest)
	}
}

// connect serves one connection and returns why it ended.
func (d *diarizer) connect(ctx context.Context, ready func()) string {
	dialing, cancel := context.WithTimeout(ctx, realtimeConnect)
	query := url.Values{"model": {d.model}}
	headers, err := d.caller.shown(dialing)
	if err != nil {
		cancel()
		return err.Error()
	}
	conn, response, err := websocket.Dial(dialing, d.caller.service.base+diarizationPath+"?"+query.Encode(), &websocket.DialOptions{
		HTTPClient: d.caller.service.client,
		HTTPHeader: headers,
	})
	cancel()
	if response != nil {
		d.caller.routed(response)
	}
	if err != nil {
		if response != nil {
			return fmt.Sprintf("the diarizer refused the connection: HTTP %d", response.StatusCode)
		}
		return "the diarizer could not be reached"
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxDiarizationEvent)
	ctx, cancel = context.WithCancel(ctx)
	sending := make(chan struct{})
	go func() {
		defer close(sending)
		defer cancel()
		d.send(ctx, conn)
	}()
	// The stretches of this connection fail once nothing adds to them.
	defer func() {
		cancel()
		<-sending
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if status := websocket.CloseStatus(err); status != -1 {
				return fmt.Sprintf("the diarizer closed the connection (code %d)", status)
			}
			return "the diarizer connection dropped"
		}
		var event diarizationEvent
		if json.Unmarshal(data, &event) != nil {
			continue
		}
		switch event.Type {
		case eventReady:
			if !(event.Step > 0 && event.Step <= maxStep.Seconds() && event.Latency >= 0 && event.Latency <= maxLatency.Seconds()) {
				return "the diarizer announced a step or a latency out of range"
			}
			d.mu.Lock()
			d.heldBack = int(event.Latency*voice.InputSampleRate) + windowSamples
			d.step = int(event.Step * voice.InputSampleRate)
			d.mu.Unlock()
			ready()
		case eventActivity:
			if slices.ContainsFunc(event.Probabilities, func(row []int) bool { return len(row) > maxVoices }) {
				return "the diarizer told more speakers apart than it may"
			}
			d.label(event.Probabilities)
		case eventError:
			d.state(StateReady, fmt.Sprintf("the diarizer failed: %.*s", errorDetailBytes, event.Error))
		}
	}
}

// send writes queued audio and keeps the connection alive.
func (d *diarizer) send(ctx context.Context, conn *websocket.Conn) {
	ping := time.NewTicker(realtimePing)
	defer ping.Stop()
	keepAlive := time.NewTicker(keepAliveEvery)
	defer keepAlive.Stop()
	wrote := false
	for {
		if audio, more := d.next(); more {
			if len(audio) > 0 {
				if conn.Write(ctx, websocket.MessageBinary, audio) != nil {
					return
				}
				wrote = true
			}
			continue
		}
		select {
		case <-d.wake:
		case <-ping.C:
			if conn.Ping(ctx) != nil {
				return
			}
		case <-keepAlive.C:
			d.mu.Lock()
			again := d.recent
			if wrote {
				again = nil
			}
			d.remember(again)
			d.mu.Unlock()
			// A connection that has sent no audio has no speakers to keep.
			if len(again) > 0 && conn.Write(ctx, websocket.MessageBinary, again) != nil {
				return
			}
			wrote = false
		case <-ctx.Done():
			return
		}
	}
}

// remember counts audio that is about to be written, and keeps its end to
// send again when the connection would otherwise fall idle: the last step the
// service heard, so that it answers too.
func (d *diarizer) remember(audio []byte) {
	d.sent += len(audio) / 2
	d.recent = append(d.recent[:len(d.recent):len(d.recent)], audio...)
	if extra := len(d.recent) - 2*d.step; extra > 0 {
		d.recent = d.recent[extra:]
	}
}

// next takes the first command off the queue: it returns audio to write, or
// closes the stretch under way where the audio written ends. What a
// connection has not taken when it ends stays queued and fails with it.
func (d *diarizer) next() (audio []byte, more bool) {
	d.mu.Lock()
	if len(d.queue) == 0 {
		d.mu.Unlock()
		return nil, false
	}
	next := d.queue[0]
	d.queue, d.queued = d.queue[1:], d.queued-len(next.audio)
	if d.open == nil {
		d.open = &stretch{from: d.sent}
	}
	var answered []*stretch
	if next.commit == nil {
		d.remember(next.audio)
	} else {
		d.open.to, d.open.result = d.sent, next.commit
		d.open, d.waiting = nil, append(d.waiting, d.open)
		answered = d.answered()
	}
	d.mu.Unlock()
	answer(answered)
	return next.audio, true
}

// answered takes the stretches whose frames the service has labelled, but for
// the end that it holds back until more audio arrives: a stretch ends in the
// silence that closed it. The caller holds the lock.
func (d *diarizer) answered() []*stretch {
	var answered []*stretch
	for len(d.waiting) > 0 && d.waiting[0].to <= d.labelled*frameSamples+d.heldBack {
		answered, d.waiting = append(answered, d.waiting[0]), d.waiting[1:]
	}
	return answered
}

func answer(stretches []*stretch) {
	for _, heard := range stretches {
		heard.result <- voice.Voices{Seconds: heard.seconds, Frames: heard.frames}
	}
}

// label takes the service's answer for the next frames, one row of
// probabilities per frame, and answers the stretches it completes. A frame
// beyond the audio that was sent belongs to no stretch.
func (d *diarizer) label(rows [][]int) {
	d.mu.Lock()
	for _, row := range rows {
		sample := d.labelled * frameSamples
		d.labelled++
		for _, ended := range d.waiting {
			if sample >= ended.from && sample < ended.to {
				ended.hear(row)
			}
		}
		if d.open != nil && sample >= d.open.from && sample < d.sent {
			d.open.hear(row)
		}
	}
	answered := d.answered()
	d.mu.Unlock()
	answer(answered)
}

// hear adds one frame to the time each speaker spoke in the stretch, and
// notes who was heard in it most likely.
func (s *stretch) hear(row []int) {
	if len(s.seconds) < len(row) {
		s.seconds = append(s.seconds, make([]float64, len(row)-len(s.seconds))...)
	}
	likeliest, heard := speakingFrom-1, int8(voice.NoSpeaker)
	for speaker, probability := range row {
		if probability >= speakingFrom {
			s.seconds[speaker] += float64(frameSamples) / voice.InputSampleRate
		}
		if probability > likeliest {
			likeliest, heard = probability, int8(speaker)
		}
	}
	s.frames = append(s.frames, heard)
}

// fail ends every stretch that was sent or queued on a connection that is
// gone, and starts the count of the next connection's samples.
func (d *diarizer) fail(reason string) {
	d.mu.Lock()
	var pending []chan voice.Voices
	for _, heard := range d.waiting {
		pending = append(pending, heard.result)
	}
	for _, next := range d.queue {
		if next.commit != nil {
			pending = append(pending, next.commit)
		}
	}
	d.waiting, d.open, d.queue, d.queued, d.buffered = nil, nil, nil, 0, false
	d.sent, d.labelled, d.recent = 0, 0, nil
	d.mu.Unlock()
	for _, result := range pending {
		result <- voice.Voices{Err: errors.New(reason)}
	}
}
