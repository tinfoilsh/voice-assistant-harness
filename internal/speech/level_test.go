package speech

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

const levelTestRate = 24000

// sentenceAt returns seconds of a voiced tone at a level in dBFS, broken by a
// pause every half second as speech is.
func sentenceAt(seconds, levelDB float64) []byte {
	amplitude := math.Sqrt2 * math.Pow(10, levelDB/20) * fullScale
	pcm := make([]byte, 2*int(seconds*levelTestRate))
	for i := range len(pcm) / 2 {
		at := float64(i) / levelTestRate
		value := 0.0
		if math.Mod(at, 0.5) < 0.4 {
			value = amplitude * math.Sin(2*math.Pi*180*at)
		}
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(value)))
	}
	return pcm
}

// loudnessOf is the level of the speech in pcm, measured apart from the
// leveler: the mean power of its louder half-second blocks.
func loudnessOf(pcm []byte) float64 {
	block := levelTestRate / 2
	var powers []float64
	for start := 0; start+block <= len(pcm)/2; start += block / 4 {
		samples := make([]float64, block)
		for i := range samples {
			samples[i] = float64(int16(binary.LittleEndian.Uint16(pcm[2*(start+i):]))) / fullScale
		}
		powers = append(powers, meanSquare(samples))
	}
	if len(powers) == 0 {
		samples := make([]float64, len(pcm)/2)
		for i := range samples {
			samples[i] = float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / fullScale
		}
		powers = []float64{meanSquare(samples)}
	}
	total := 0.0
	for _, power := range powers {
		total += power
	}
	gate := total / float64(len(powers)) / 10
	kept, count := 0.0, 0
	for _, power := range powers {
		if power >= gate {
			kept += power
			count++
		}
	}
	return 10 * math.Log10(kept/float64(count))
}

func levelFrom(pcm []byte, packet int, wait bool, gainDB float64) ([]byte, float64) {
	leveler := NewLeveler(levelTestRate, wait, gainDB)
	var out []byte
	for len(pcm) > 0 {
		size := min(packet, len(pcm))
		out = append(out, leveler.Feed(pcm[:size])...)
		pcm = pcm[size:]
	}
	return append(out, leveler.Flush()...), leveler.GainDB()
}

func level(pcm []byte, packet int) []byte {
	out, _ := levelFrom(pcm, packet, true, 0)
	return out
}

// levelTolerance allows for the two measures of loudness: the leveler counts
// frames of speech, the test half seconds that include the pauses.
const levelTolerance = 1.5

func TestSentencesComeOutAtOneLevel(t *testing.T) {
	lowest, highest := math.Inf(1), math.Inf(-1)
	for _, levelDB := range []float64{-38, -30, -23, -14, -8} {
		sentence := sentenceAt(2.5, levelDB)
		out := level(sentence, 4800)
		if len(out) != len(sentence) {
			t.Fatalf("a sentence of %d bytes came out as %d", len(sentence), len(out))
		}
		got := loudnessOf(out)
		if math.Abs(got-levelTargetDB) > levelTolerance {
			t.Errorf("a sentence spoken at %.0f dBFS came out at %.1f dBFS, want %.0f", levelDB, got, levelTargetDB)
		}
		lowest, highest = math.Min(lowest, got), math.Max(highest, got)
	}
	if highest-lowest > 0.5 {
		t.Errorf("sentences came out between %.1f and %.1f dBFS", lowest, highest)
	}
}

func TestLevelDoesNotDependOnPacketBoundaries(t *testing.T) {
	sentence := sentenceAt(1.7, -31)
	whole := level(sentence, len(sentence))
	for _, packet := range []int{1, 333, 961, 4096} {
		if !bytes.Equal(level(sentence, packet), whole) {
			t.Fatalf("packets of %d bytes changed the audio", packet)
		}
	}
}

func TestNothingIsPassedOnBeforeTheLevelIsKnown(t *testing.T) {
	leveler := NewLeveler(levelTestRate, true, 0)
	sentence := sentenceAt(1, -35)
	early := leveler.Feed(sentence[:2*levelTestRate/5])
	if len(early) != 0 {
		t.Fatalf("%d bytes were passed on after a fifth of a second", len(early))
	}
	if soon := leveler.Feed(sentence[2*levelTestRate/5 : 2*levelTestRate/2]); len(soon) == 0 {
		t.Fatal("nothing was passed on after half a second")
	}
}

func TestSentenceThatCannotWaitIsPassedOnAtOnce(t *testing.T) {
	sentence := sentenceAt(2, -35)
	tenth := 2 * levelTestRate / 10

	// A first packet with enough speech sets the gain by itself.
	leveler := NewLeveler(levelTestRate, false, 0)
	first := leveler.Feed(sentence[:4*tenth])
	if len(first) != 4*tenth {
		t.Fatalf("%d of the first %d bytes were passed on", len(first), 4*tenth)
	}
	out := append(append(first, leveler.Feed(sentence[4*tenth:])...), leveler.Flush()...)
	if got := loudnessOf(out[:levelTestRate]); math.Abs(got-levelTargetDB) > levelTolerance {
		t.Fatalf("the first half second came out at %.1f dBFS", got)
	}

	// A first packet with little speech leans on the gain of the voice's
	// last sentence, and the level is found as the sentence goes on.
	for _, last := range []float64{12, 0} {
		leveler := NewLeveler(levelTestRate, false, last)
		first := leveler.Feed(sentence[:tenth/2])
		if frame := 2 * int(levelTestRate*levelFrameSeconds); tenth/2-len(first) >= frame {
			t.Fatalf("%d of the first %d bytes were passed on", len(first), tenth/2)
		}
		if gain := leveler.GainDB(); math.Abs(gain-last) > 2.5 {
			t.Fatalf("a twentieth of a second moved the gain from %.0f to %.1f dB", last, gain)
		}
		out := append(append(first, leveler.Feed(sentence[tenth/2:])...), leveler.Flush()...)
		if len(out) != len(sentence) {
			t.Fatalf("a sentence of %d bytes came out as %d", len(sentence), len(out))
		}
		if got := loudnessOf(out[len(out)-levelTestRate:]); math.Abs(got-levelTargetDB) > levelTolerance {
			t.Fatalf("from a gain of %.0f dB the last half second came out at %.1f dBFS", last, got)
		}
	}
}

func TestShortAndSilentAudioKeepTheirLength(t *testing.T) {
	short := sentenceAt(0.1, -35)
	if out := level(short, 480); len(out) != len(short) || math.Abs(loudnessOf(out)-levelTargetDB) > levelTolerance {
		t.Fatalf("a tenth of a second came out as %d bytes at %.1f dBFS", len(out), loudnessOf(out))
	}
	silence := make([]byte, 2*levelTestRate)
	if out := level(silence, 4800); !bytes.Equal(out, silence) {
		t.Fatal("silence was changed")
	}
	if out := level(nil, 1); len(out) != 0 {
		t.Fatalf("no audio came out as %d bytes", len(out))
	}
}

func TestGainMovesSlowlyOnceAudioIsPassedOn(t *testing.T) {
	// A sentence that starts quiet and turns loud is not snapped to the target.
	sentence := append(sentenceAt(0.5, -35), sentenceAt(1, -15)...)
	out := level(sentence, 4800)
	loud := out[len(out)-2*levelTestRate/2:]
	if got := loudnessOf(loud); got < -15 {
		t.Fatalf("the loud end came out at %.1f dBFS: the gain fell faster than %.0f dB a second", got, levelSlewDB)
	}
	for i := range len(out) / 2 {
		if sample := int16(binary.LittleEndian.Uint16(out[2*i:])); sample == math.MaxInt16 || sample == math.MinInt16 {
			t.Fatal("the raised audio was clipped")
		}
	}
}
