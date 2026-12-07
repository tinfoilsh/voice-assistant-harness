package voice

import (
	"slices"
	"strings"
	"testing"
	"time"
)

type found struct {
	event endpoint
	at    int
}

// points runs a pattern of speech (s) and silence (.), one character for each
// 32 ms window.
func points(pattern string, detection TurnDetection) []found {
	endpointer := newEndpointer(&detection)
	var events []found
	for at, char := range pattern {
		probability := float32(0.05)
		if char == 's' {
			probability = 0.9
		}
		for _, event := range endpointer.feed(probability) {
			events = append(events, found{event, at})
		}
	}
	return events
}

func kinds(events []found) []endpoint {
	var all []endpoint
	for _, event := range events {
		all = append(all, event.event)
	}
	return all
}

func TestEndpointer(t *testing.T) {
	silence := func(windows int) string { return strings.Repeat(".", windows) }
	plain := TurnDetection{Type: TurnSilence, Threshold: startThreshold, SilenceDurationMS: int(endSilence.Milliseconds())}

	t.Run("closes the segment after 320 ms of silence and the turn after 640 ms", func(t *testing.T) {
		want := []found{{segmentStart, 2}, {speechConfirmed, 6}, {segmentKept, 21}, {turnEnd, 31}}
		if got := points("..ssssssssss"+silence(25), plain); !slices.Equal(got, want) {
			t.Fatalf("%v", got)
		}
	})
	t.Run("continues the turn when speech resumes after a short pause", func(t *testing.T) {
		want := []endpoint{segmentStart, speechConfirmed, segmentKept, segmentStart, speechConfirmed, segmentKept, turnEnd}
		if got := kinds(points("ssssssss"+silence(14)+"ssssssss"+silence(25), plain)); !slices.Equal(got, want) {
			t.Fatalf("%v", got)
		}
	})
	t.Run("drops a sound too short to be speech", func(t *testing.T) {
		if got := points("..ss"+silence(30), plain); !slices.Equal(got, []found{{segmentStart, 2}, {segmentDropped, 13}}) {
			t.Fatalf("%v", got)
		}
	})
	t.Run("ends the turn at the real speech when a short sound follows it", func(t *testing.T) {
		got := points("ssssssss"+silence(12)+"s"+silence(30), plain)
		want := []endpoint{segmentStart, speechConfirmed, segmentKept, segmentStart, segmentDropped, turnEnd}
		// The short sound holds the turn open only until its own segment
		// closes.
		if !slices.Equal(kinds(got), want) || got[len(got)-1].at != 30 {
			t.Fatalf("%v", got)
		}
	})
	t.Run("holds the turn open for speech that starts just before the deadline", func(t *testing.T) {
		got := points("ssssssss"+silence(19)+"ssssssss"+silence(25), plain)
		if last := got[len(got)-1]; last != (found{turnEnd, 54}) || slices.Index(kinds(got), turnEnd) != len(got)-1 {
			t.Fatalf("%v", got)
		}
	})
	t.Run("takes the silence that ends a turn from the settings", func(t *testing.T) {
		for silence, want := range map[time.Duration]int{eagerness[EagernessHigh].end: 22, eagerness[EagernessLow].end: 37} {
			eager := EagernessHigh
			if silence == eagerness[EagernessLow].end {
				eager = EagernessLow
			}
			got := points("ssssssss"+strings.Repeat(".", 40), TurnDetection{Type: TurnSemantic, Eagerness: eager})
			if last := got[len(got)-1]; last != (found{turnEnd, want}) {
				t.Fatalf("with %v of silence: %v", silence, got)
			}
		}
		short := points("ssssssss"+strings.Repeat(".", 40), TurnDetection{Type: TurnSilence, Threshold: startThreshold, SilenceDurationMS: 200})
		if want := []found{{segmentStart, 0}, {speechConfirmed, 4}, {segmentKept, 13}, {turnEnd, 13}}; !slices.Equal(short, want) {
			t.Fatalf("with 200 ms of silence: %v", short)
		}
	})
	t.Run("counts as speech what reaches the threshold of the settings", func(t *testing.T) {
		strict := newEndpointer(&TurnDetection{Type: TurnSilence, Threshold: 0.95, SilenceDurationMS: 640})
		if events := strict.feed(0.9); len(events) != 0 || !strict.idle() {
			t.Fatalf("0.9 opened a segment at the threshold 0.95: %v", events)
		}
		if events := strict.feed(0.96); !slices.Equal(events, []endpoint{segmentStart}) || strict.voicedFor() != windowDuration {
			t.Fatalf("%v", events)
		}
	})
}
