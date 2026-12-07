package vad

import (
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"math"
	"testing"
)

// speech is synthetic speech with a pause in it, and reference what Silero's
// ONNX file answers for each of its windows on onnxruntime: see weights.py.
var (
	//go:embed testdata/speech.s16le
	speech []byte
	//go:embed testdata/reference.json
	reference []byte
)

// tolerance is how far a probability may be from onnxruntime's. The two sum
// in different orders, and a difference is carried on through the state.
const tolerance = 1e-4

func windows(t testing.TB) [][]int16 {
	t.Helper()
	var all [][]int16
	for start := 0; start+2*Window <= len(speech); start += 2 * Window {
		window := make([]int16, Window)
		for index := range window {
			window[index] = int16(binary.LittleEndian.Uint16(speech[start+2*index:]))
		}
		all = append(all, window)
	}
	return all
}

func TestProbabilitiesMatchTheOriginalModel(t *testing.T) {
	var expected []float32
	if err := json.Unmarshal(reference, &expected); err != nil {
		t.Fatal(err)
	}
	clip := windows(t)
	if len(clip) != len(expected) || len(clip) < 100 {
		t.Fatalf("%d windows and %d reference answers", len(clip), len(expected))
	}
	var detector Detector
	worst, spoken, silent := 0.0, 0, 0
	for index, window := range clip {
		probability := detector.Probability(window)
		worst = max(worst, math.Abs(float64(probability-expected[index])))
		if expected[index] >= 0.5 {
			spoken++
		} else if expected[index] < 0.35 {
			silent++
		}
	}
	if worst > tolerance {
		t.Errorf("a probability is %.2g from the original model's", worst)
	}
	if spoken < 20 || silent < 20 {
		t.Errorf("the clip has %d windows of speech and %d of silence: it does not test both", spoken, silent)
	}
}

func TestResetStartsANewStream(t *testing.T) {
	clip := windows(t)[:40]
	var detector Detector
	var first []float32
	for _, window := range clip {
		first = append(first, detector.Probability(window))
	}
	detector.Reset()
	for index, window := range clip {
		if probability := detector.Probability(window); probability != first[index] {
			t.Fatalf("window %d scores %v after a reset and %v in a new detector", index, probability, first[index])
		}
	}
}

func BenchmarkProbability(b *testing.B) {
	clip := windows(b)
	var detector Detector
	for index := 0; b.Loop(); index++ {
		detector.Probability(clip[index%len(clip)])
	}
}
