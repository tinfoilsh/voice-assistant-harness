package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/tinfoilsh/voice-assistant-harness/internal/voice"
)

const (
	diarizationPath  = "/v1/audio/diarization"
	diarizationModel = "nemotron-3-diarization"
	modelHeader      = "X-Tinfoil-Model"
	// maxDiarizationEvent bounds one event from the diarizer.
	maxDiarizationEvent = 1 << 20
	// maxQueuedSpeech bounds the audio held for a diarizer that is slow or
	// reconnecting: thirty seconds of speech.
	maxQueuedSpeech = 30 * voice.InputSampleRate * 2
	// tailSamples of silence follow each stretch: the model reads ahead, and
	// answers for a stretch's last frame once it has that much more audio.
	tailSamples = voice.InputSampleRate * 4 / 10
	// The service ends a connection that sends nothing for a quarter of an
	// hour, and forgets its speakers. A little silence keeps it.
	keepAliveEvery   = 5 * time.Minute
	keepAliveSamples = voice.InputSampleRate / 10
	// frameSamples is the audio one row of an activity event covers.
	frameSamples = voice.InputSampleRate / 100
	// speakingFrom is the probability, in percent, from which a speaker
	// counts as speaking in a frame.
	speakingFrom = 50

	eventReady    = "ready"
	eventActivity = "activity"
)

// diarizer keeps one connection to the diarization service for a session,
// reconnecting when it drops. A new connection numbers its speakers anew, and
// the stretches sent or queued on a connection that dropped fail with it.
type diarizer struct {
	service *Service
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
	// sent counts the samples written on the connection, silence included,
	// and labelled the frames the service has answered for.
	sent, labelled int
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
	result   chan voice.Voices
}

type diarizationEvent struct {
	Type          string          `json:"type"`
	Probabilities [][]int         `json:"probabilities"`
	Error         json.RawMessage `json:"error"`
}

func (c *caller) Diarize(ctx context.Context, state func(string, string)) voice.Diarizer {
	if c.service.diarizer == "" {
		return nil
	}
	ctx, stop := context.WithCancel(ctx)
	d := &diarizer{service: c.service, state: state, stop: stop, stopped: make(chan struct{}), wake: make(chan struct{}, 1)}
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

// connect serves one connection and returns why it ended. The service gets
// the audio and nothing of the caller.
func (d *diarizer) connect(ctx context.Context, ready func()) string {
	dialing, cancel := context.WithTimeout(ctx, realtimeConnect)
	conn, response, err := websocket.Dial(dialing, d.service.diarizer+diarizationPath, &websocket.DialOptions{
		HTTPHeader: http.Header{modelHeader: {diarizationModel}},
	})
	cancel()
	if err != nil {
		if response != nil {
			return fmt.Sprintf("the diarizer refused the connection: HTTP %d", response.StatusCode)
		}
		return "the diarizer could not be reached"
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxDiarizationEvent)
	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	go func() {
		defer cancel()
		d.send(ctx, conn)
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
			ready()
		case eventActivity:
			d.label(event.Probabilities)
		case eventError:
			d.state(StateReady, fmt.Sprintf("the diarizer failed: %.*s", errorDetailBytes, event.Error))
		}
	}
}

// send writes queued audio, follows each stretch with its tail of silence,
// and keeps the connection alive.
func (d *diarizer) send(ctx context.Context, conn *websocket.Conn) {
	ping := time.NewTicker(realtimePing)
	defer ping.Stop()
	keepAlive := time.NewTicker(keepAliveEvery)
	defer keepAlive.Stop()
	wrote := false
	for {
		d.mu.Lock()
		queue := d.queue
		d.queue, d.queued = nil, 0
		d.mu.Unlock()
		for _, next := range queue {
			audio := next.audio
			d.mu.Lock()
			if next.commit == nil {
				if d.open == nil {
					d.open = &stretch{from: d.sent}
				}
			} else {
				ended := d.open
				if ended == nil {
					ended = &stretch{from: d.sent}
				}
				ended.to, ended.result = d.sent, next.commit
				d.open, d.waiting = nil, append(d.waiting, ended)
				audio = make([]byte, 2*tailSamples)
			}
			d.sent += len(audio) / 2
			d.mu.Unlock()
			if conn.Write(ctx, websocket.MessageBinary, audio) != nil {
				return
			}
			wrote = true
		}
		select {
		case <-d.wake:
		case <-ping.C:
			if conn.Ping(ctx) != nil {
				return
			}
		case <-keepAlive.C:
			if !wrote {
				d.mu.Lock()
				d.sent += keepAliveSamples
				d.mu.Unlock()
				if conn.Write(ctx, websocket.MessageBinary, make([]byte, 2*keepAliveSamples)) != nil {
					return
				}
			}
			wrote = false
		case <-ctx.Done():
			return
		}
	}
}

// label takes the service's answer for the next frames, one row of
// probabilities per frame, and answers the stretches it completes.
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
		if d.open != nil && sample >= d.open.from {
			d.open.hear(row)
		}
	}
	var answered []*stretch
	for len(d.waiting) > 0 && d.waiting[0].to <= d.labelled*frameSamples {
		answered, d.waiting = append(answered, d.waiting[0]), d.waiting[1:]
	}
	d.mu.Unlock()
	for _, heard := range answered {
		heard.result <- voice.Voices{Seconds: heard.seconds}
	}
}

// hear adds one frame to the time each speaker spoke in the stretch.
func (s *stretch) hear(row []int) {
	if len(s.seconds) < len(row) {
		s.seconds = append(s.seconds, make([]float64, len(row)-len(s.seconds))...)
	}
	for speaker, probability := range row {
		if probability >= speakingFrom {
			s.seconds[speaker] += float64(frameSamples) / voice.InputSampleRate
		}
	}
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
	d.sent, d.labelled = 0, 0
	d.mu.Unlock()
	for _, result := range pending {
		result <- voice.Voices{Err: errors.New(reason)}
	}
}
