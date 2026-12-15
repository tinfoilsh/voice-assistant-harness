package worker

import (
	"testing"
	"time"
)

func TestPaceHoldsAudioToTheClock(t *testing.T) {
	began := time.Now()
	heard := newPace(10*time.Second, began)
	// What a session may be ahead by is taken at once.
	if wait := heard.take(10*time.Second, began); wait != 0 {
		t.Fatalf("audio within the allowance waits %v", wait)
	}
	// More waits until the clock has caught up with it at its pace.
	if wait := heard.take(4*time.Second, began); wait != 4*time.Second/catchUp {
		t.Fatalf("4 s of audio beyond the allowance waits %v", wait)
	}
	// A microphone's audio never waits: it comes as fast as the clock.
	at := began.Add(4 * time.Second / catchUp)
	for range 100 {
		at = at.Add(time.Second)
		if wait := heard.take(time.Second, at); wait != 0 {
			t.Fatalf("a second of audio after a second waits %v", wait)
		}
	}
	// And a caller that was quiet for long is ahead by no more than before.
	at = at.Add(time.Hour)
	if wait := heard.take(12*time.Second, at); wait != 2*time.Second/catchUp {
		t.Fatalf("12 s of audio after an hour of none waits %v", wait)
	}
}
