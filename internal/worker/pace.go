package worker

import (
	"time"

	"github.com/tinfoilsh/voice-harness/internal/voice"
)

const (
	// catchUp is how many times faster than the clock a caller's allowance
	// of audio grows back.
	catchUp = 2
	// sampleBytes is the size of one sample of a caller's 16-bit audio.
	sampleBytes = 2
)

// lasting is how long audio in the format a caller sends lasts.
func lasting(pcm []byte) time.Duration {
	return time.Duration(len(pcm)/sampleBytes) * time.Second / voice.InputSampleRate
}

// pace holds a caller's audio to the speed of a microphone. Hearing audio
// takes processor time that all sessions share, and a client can send audio
// far faster than anyone speaks it.
type pace struct {
	// allowance is the audio the caller may still send at once, as of at. It
	// grows with the clock, up to most.
	allowance, most time.Duration
	at              time.Time
}

func newPace(most time.Duration, now time.Time) *pace {
	return &pace{allowance: most, most: most, at: now}
}

// take counts audio that a caller sent and returns how long the caller's next
// event has to wait for the clock.
func (p *pace) take(audio time.Duration, now time.Time) time.Duration {
	p.allowance = min(p.most, p.allowance+catchUp*now.Sub(p.at)) - audio
	p.at = now
	if p.allowance >= 0 {
		return 0
	}
	return -p.allowance / catchUp
}
