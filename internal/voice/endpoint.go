package voice

import (
	"time"

	"github.com/tinfoilsh/voice-assistant-harness/internal/vad"
)

// windowDuration is the audio one speech probability covers.
const (
	windowDuration = vad.Window * time.Second / vad.SampleRate
	windowBytes    = 2 * vad.Window
)

// windows is how many probabilities a duration takes, one at least.
func windows(duration time.Duration) int {
	return max(1, int((duration+windowDuration/2)/windowDuration))
}

// endpoint is something an endpointer found in the audio.
type endpoint int

const (
	// segmentStart: a sound that may be speech began.
	segmentStart endpoint = iota
	// speechConfirmed: the segment has lasted long enough to be someone
	// talking, and a turn is open.
	speechConfirmed
	// segmentKept and segmentDropped: the segment's silence closed it, as
	// speech or as a noise that was too short to be speech.
	segmentKept
	segmentDropped
	// turnEnd: the silence since the turn's last speech ended the turn.
	turnEnd
)

// endpointer turns the speech probability of each window into segments and
// turns. A turn is one or more segments of speech.
type endpointer struct {
	start, stop    float32
	minSpeech      int
	segmentSilence int
	endSilence     int

	inSegment bool
	confirmed bool
	voiced    int
	silent    int
	// turnOpen: confirmed speech was heard and the turn has not ended.
	turnOpen bool
	// sinceSpeech counts the windows since the last one of confirmed speech.
	sinceSpeech int
}

func newEndpointer(detection *TurnDetection) endpointer {
	e := endpointer{start: startThreshold, minSpeech: windows(minSpeech), endSilence: windows(endSilence)}
	switch detection.Type {
	case TurnSemantic:
		e.endSilence = windows(eagerness[detection.Eagerness].end)
	case TurnSilence:
		e.start = float32(detection.Threshold)
		e.endSilence = windows(time.Duration(detection.SilenceDurationMS) * time.Millisecond)
	}
	e.stop = stopRatio * e.start
	e.segmentSilence = min(windows(segmentSilence), e.endSilence)
	return e
}

// reset forgets the segment and the turn under way.
func (e *endpointer) reset() {
	e.inSegment, e.confirmed, e.turnOpen = false, false, false
	e.voiced, e.silent, e.sinceSpeech = 0, 0, 0
}

// voicedFor is the speech heard in the segment under way.
func (e *endpointer) voicedFor() time.Duration {
	if !e.inSegment {
		return 0
	}
	return time.Duration(e.voiced) * windowDuration
}

// idle reports that neither a segment nor a turn is under way.
func (e *endpointer) idle() bool { return !e.inSegment && !e.turnOpen }

func (e *endpointer) feed(probability float32) []endpoint {
	var events []endpoint
	e.sinceSpeech++
	switch {
	case !e.inSegment:
		if probability >= e.start {
			e.inSegment, e.confirmed, e.voiced, e.silent = true, false, 1, 0
			events = e.confirm(append(events, segmentStart))
		}
	case probability >= e.stop:
		e.voiced++
		e.silent = 0
		events = e.confirm(events)
	default:
		e.silent++
		if e.silent >= e.segmentSilence {
			e.inSegment = false
			if e.confirmed {
				events = append(events, segmentKept)
			} else {
				events = append(events, segmentDropped)
			}
		}
	}
	// A segment that is still open, even an unconfirmed one, holds the turn
	// open.
	if !e.turnOpen || e.inSegment || e.sinceSpeech < e.endSilence {
		return events
	}
	e.turnOpen = false
	return append(events, turnEnd)
}

func (e *endpointer) confirm(events []endpoint) []endpoint {
	if !e.confirmed && e.voiced >= e.minSpeech {
		e.confirmed, e.turnOpen = true, true
		events = append(events, speechConfirmed)
	}
	if e.confirmed {
		e.sinceSpeech = 0
	}
	return events
}
