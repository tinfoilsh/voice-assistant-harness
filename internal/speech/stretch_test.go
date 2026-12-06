package speech

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

const testRate = 24000

// voiced is a 150 Hz harmonic tone with a slow wobble between two short
// silences.
func voiced(seconds float64) []byte {
	quiet := testRate / 10
	samples := make([]float64, quiet)
	for i := range int(testRate * seconds) {
		t := float64(i) / testRate
		tone := 0.0
		for harmonic := 1.0; harmonic <= 3; harmonic++ {
			tone += math.Sin(2*math.Pi*150*harmonic*t) / harmonic
		}
		samples = append(samples, 6000*tone*(0.7+0.3*math.Sin(2*math.Pi*3*t)))
	}
	samples = append(samples, make([]float64, quiet)...)
	pcm := make([]byte, 2*len(samples))
	for i, sample := range samples {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(sample)))
	}
	return pcm
}

func stretch(pcm []byte, speed float64, packet int) []byte {
	stretcher := NewStretcher(speed, testRate)
	var out []byte
	for i := 0; i < len(pcm); i += packet {
		out = append(out, stretcher.Feed(pcm[i:min(i+packet, len(pcm))])...)
	}
	return append(out, stretcher.Flush()...)
}

func floats(pcm []byte) []float64 {
	out := make([]float64, len(pcm)/2)
	for i := range out {
		out[i] = float64(int16(binary.LittleEndian.Uint16(pcm[2*i:])))
	}
	return out
}

func rms(samples []float64) float64 {
	return math.Sqrt(dot(samples, samples, 1) / float64(len(samples)))
}

// tonePeriod is the lag, near the period of a 150 Hz tone, at which samples
// repeat best.
func tonePeriod(samples []float64) int {
	best, bestScore := 0, math.Inf(-1)
	for lag := 100; lag <= 240; lag++ {
		if score := dot(samples[lag:], samples[:len(samples)-lag], 1); score > bestScore {
			best, bestScore = lag, score
		}
	}
	return best
}

func TestStretchKeepsLengthPitchAndLevel(t *testing.T) {
	pcm := voiced(2)
	source := floats(pcm)
	for _, speed := range []float64{0.5, 0.75, 1.25, 1.5, 2} {
		out := floats(stretch(pcm, speed, 19200))
		if want := int(math.RoundToEven(float64(len(source)) / speed)); len(out) != want {
			t.Fatalf("speed %v: %d samples, want %d", speed, len(out), want)
		}
		edge := int(0.2 * testRate / speed)
		body := out[edge : len(out)-edge]
		if period := tonePeriod(body); period != testRate/150 {
			t.Fatalf("speed %v: the tone repeats every %d samples, want %d", speed, period, testRate/150)
		}
		if got, want := rms(body), rms(source[4800:len(source)-4800]); math.Abs(got-want) > 0.05*want {
			t.Fatalf("speed %v: level %.0f, want about %.0f", speed, got, want)
		}
	}
}

func TestStretchDoesNotDependOnPacketBoundaries(t *testing.T) {
	pcm := voiced(1)
	whole := stretch(pcm, 1.3, len(pcm))
	for _, packet := range []int{3841, 96000} {
		if !bytes.Equal(stretch(pcm, 1.3, packet), whole) {
			t.Fatalf("packets of %d bytes change the output", packet)
		}
	}
}

func TestStretchOfShortAndEmptyAudio(t *testing.T) {
	if out := stretch(nil, 1.5, 100); len(out) != 0 {
		t.Fatalf("no audio became %d bytes", len(out))
	}
	short := make([]byte, 600) // shorter than one frame
	for i := 0; i < len(short); i += 2 {
		binary.LittleEndian.PutUint16(short[i:], 1000)
	}
	if out := stretch(short, 1.5, 100); len(out)/2 != 200 {
		t.Fatalf("300 samples at 1.5 became %d", len(out)/2)
	}
	if out := stretch(short, 0.5, 100); len(out)/2 != 600 {
		t.Fatalf("300 samples at 0.5 became %d", len(out)/2)
	}
}

func BenchmarkStretch(b *testing.B) {
	pcm := voiced(10)
	b.SetBytes(int64(len(pcm)))
	for b.Loop() {
		stretch(pcm, 1.5, 96000)
	}
}
