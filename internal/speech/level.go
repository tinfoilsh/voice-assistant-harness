package speech

import (
	"encoding/binary"
	"math"
)

const (
	// levelTargetDB is the loudness each sentence is brought to, in decibels
	// below full scale.
	levelTargetDB     = -23.0
	levelFrameSeconds = 0.020
	// Loudness is the mean power of the frames above levelFloorDB that are
	// within levelGateDB of the mean of those, which leaves out the pauses,
	// however long, and the breath before a sentence.
	levelFloorDB = -60
	levelGateDB  = 30.0
	// A frame above levelSpeechDB is speech for certain: it is as far below
	// the target as the gain reaches.
	levelSpeechDB = -45
	// levelHoldSeconds of a sentence's speech show its level well enough to
	// set the gain by it alone.
	levelHoldSeconds = 0.3
	// levelSlewDB is the most the gain moves in a second once audio is
	// passed on, as more of the sentence shows its level.
	levelSlewDB = 6.0
	// levelMaxGainDB bounds the gain either way.
	levelMaxGainDB = 20.0
	// Samples above levelCeiling are rounded off instead of clipped.
	levelCeiling = 0.89
	fullScale    = 32768.0
)

// Leveler brings the sentences of a reply to one loudness. A voice returns
// each sentence it is asked for at a level of its own, which a listener
// hears as a volume that jumps between sentences.
type Leveler struct {
	frame int
	hold  int     // frames of speech to hear before passing audio on
	slew  float64 // the most the gain moves from one frame to the next
	// held is audio whose gain is not yet set: everything until enough
	// speech was heard, then the samples short of a frame.
	held   []float64
	judged int    // samples of held already counted
	odd    []byte // a sample whose second byte has yet to arrive
	// frames and power count the frames heard at each whole decibel from
	// levelFloorDB up to full scale.
	frames [1 - levelFloorDB]int
	power  [1 - levelFloorDB]float64
	speech int // frames above levelSpeechDB
	gainDB float64
	// wait holds the sentence until enough of its speech was heard.
	wait    bool
	passing bool
}

// NewLeveler returns a leveler for one sentence of mono 16-bit PCM. A
// sentence that can wait is held until enough of its speech was heard. One
// that cannot is passed on from the first audio that arrives, at a gain
// between gainDB, the one the voice's last sentence ended with, and what that
// first audio calls for.
func NewLeveler(sampleRate int, wait bool, gainDB float64) *Leveler {
	return &Leveler{
		frame:  int(float64(sampleRate) * levelFrameSeconds),
		hold:   int(levelHoldSeconds / levelFrameSeconds),
		slew:   levelSlewDB * levelFrameSeconds,
		gainDB: gainDB,
		wait:   wait,
	}
}

// GainDB is the gain the sentence has reached.
func (l *Leveler) GainDB() float64 {
	return l.gainDB
}

// Feed adds audio the voice spoke and returns the audio that is ready.
func (l *Leveler) Feed(pcm []byte) []byte {
	data := append(l.odd, pcm...)
	whole := len(data) / 2
	for i := range whole {
		l.held = append(l.held, float64(int16(binary.LittleEndian.Uint16(data[2*i:])))/fullScale)
	}
	l.odd = append([]byte(nil), data[2*whole:]...)

	var out []float64
	for len(l.held)-l.judged >= l.frame {
		frame := l.held[l.judged : l.judged+l.frame]
		l.judged += l.frame
		l.hear(frame)
		if l.passing {
			out = append(out, l.apply(frame, l.toward(l.wanted()))...)
			l.held, l.judged = l.held[l.judged:], 0
		} else if l.speech >= l.hold {
			out = append(out, l.release(1)...)
		}
	}
	if !l.passing && !l.wait && l.judged > 0 {
		// The less speech there was to hear, the more the last gain counts.
		out = append(out, l.release(float64(l.speech)/float64(l.hold))...)
	}
	return encode(out)
}

// release moves the gain the given part of the way to what the speech heard
// so far calls for, and returns the frames held until now.
func (l *Leveler) release(trust float64) []float64 {
	l.passing = true
	l.gainDB += trust * (l.wanted() - l.gainDB)
	out := l.apply(l.held[:l.judged], l.gainDB)
	l.held, l.judged = l.held[l.judged:], 0
	return out
}

// Flush returns the audio left once the voice has finished the sentence.
func (l *Leveler) Flush() []byte {
	var out []float64
	if !l.passing {
		l.judged = len(l.held) / l.frame * l.frame
		out = l.release(1)
	}
	out = append(out, l.apply(l.held, l.gainDB)...)
	l.held, l.judged = nil, 0
	return encode(out)
}

// hear counts a frame at its level.
func (l *Leveler) hear(frame []float64) {
	power := meanSquare(frame)
	if power == 0 {
		return
	}
	level := int(math.Floor(10*math.Log10(power))) - levelFloorDB
	if level < 0 {
		return
	}
	level = min(level, len(l.frames)-1)
	l.frames[level]++
	l.power[level] += power
	if level >= levelSpeechDB-levelFloorDB {
		l.speech++
	}
}

// loudness is the level of the speech heard so far.
func (l *Leveler) loudness() float64 {
	mean := func(from int) float64 {
		frames, power := 0, 0.0
		for level := max(from, 0); level < len(l.frames); level++ {
			frames += l.frames[level]
			power += l.power[level]
		}
		return 10 * math.Log10(power/float64(frames))
	}
	return mean(int(math.Ceil(mean(0)-levelGateDB)) - levelFloorDB)
}

// wanted is the gain that brings the speech heard so far to the target, or
// the gain in place while no speech was heard.
func (l *Leveler) wanted() float64 {
	if l.speech == 0 {
		return l.gainDB
	}
	return math.Max(-levelMaxGainDB, math.Min(levelMaxGainDB, levelTargetDB-l.loudness()))
}

// toward is the gain a frame ends at on the way to the gain that is wanted.
func (l *Leveler) toward(wanted float64) float64 {
	return l.gainDB + math.Max(-l.slew, math.Min(l.slew, wanted-l.gainDB))
}

// apply returns samples with a gain that moves evenly from the current one
// to end, which becomes the current one.
func (l *Leveler) apply(samples []float64, end float64) []float64 {
	out := make([]float64, len(samples))
	for i, sample := range samples {
		gainDB := l.gainDB + (end-l.gainDB)*float64(i+1)/float64(len(samples))
		out[i] = rounded(sample * math.Pow(10, gainDB/20))
	}
	l.gainDB = end
	return out
}

// rounded keeps a sample below full scale without a hard edge.
func rounded(sample float64) float64 {
	size := math.Abs(sample)
	if size <= levelCeiling {
		return sample
	}
	room := 1 - levelCeiling
	return math.Copysign(levelCeiling+room*math.Tanh((size-levelCeiling)/room), sample)
}

func meanSquare(samples []float64) float64 {
	sum := 0.0
	for _, sample := range samples {
		sum += sample * sample
	}
	return sum / float64(len(samples))
}

func encode(samples []float64) []byte {
	pcm := make([]byte, 2*len(samples))
	for i, sample := range samples {
		value := math.Max(math.MinInt16, math.Min(math.MaxInt16, math.RoundToEven(sample*fullScale)))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(value)))
	}
	return pcm
}
