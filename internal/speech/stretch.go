package speech

import (
	"encoding/binary"
	"math"
)

// A reply plays faster or slower than the voice spoke it by WSOLA (waveform
// similarity overlap-add): frames are laid down a fixed hop apart, each taken
// from where the speed puts it in the voice's audio, moved by up to the search
// range to where it best continues the frame before it. A frame keeps its
// samples, so the voice keeps its pitch.
const (
	MinSpeed = 0.5
	MaxSpeed = 2.0

	stretchFrameSeconds  = 0.030
	stretchSearchSeconds = 0.010
	// A frame quieter than this mean square has nothing to align.
	stretchSilenceMeanSquare = 1e3
	stretchNormFloor         = 1e-3
	// Input the stretcher has passed is dropped once this many frames of it
	// have built up.
	stretchKeepFrames = 4
)

// ValidSpeed reports whether a reply can be played at the speed.
func ValidSpeed(speed float64) bool {
	return speed >= MinSpeed && speed <= MaxSpeed
}

// Stretcher changes the speed of mono 16-bit PCM as it arrives.
type Stretcher struct {
	speed    float64
	frame    int
	hop      int
	search   int
	window   []float64
	buffer   []float64
	base     int // position in the input of buffer[0]
	index    int // frames laid down so far
	previous int // position in the input of the last frame
	tail     []float64
	odd      []byte // a sample whose second byte has yet to arrive
	received int
	produced int
}

func NewStretcher(speed float64, sampleRate int) *Stretcher {
	frame := int(float64(sampleRate)*stretchFrameSeconds) / 2 * 2
	window := make([]float64, frame)
	for i := range window {
		window[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(frame))
	}
	return &Stretcher{
		speed: speed, frame: frame, hop: frame / 2, search: int(float64(sampleRate) * stretchSearchSeconds),
		window: window, tail: make([]float64, frame/2),
	}
}

// Feed adds audio the voice spoke and returns the audio that now plays.
func (s *Stretcher) Feed(pcm []byte) []byte {
	data := append(s.odd, pcm...)
	whole := len(data) / 2
	for i := range whole {
		s.buffer = append(s.buffer, float64(int16(binary.LittleEndian.Uint16(data[2*i:]))))
	}
	s.odd = append([]byte(nil), data[2*whole:]...)
	s.received += whole
	return s.emit(s.lay())
}

// Flush returns the audio left once the voice has finished, so the whole
// reply is its length divided by the speed.
func (s *Stretcher) Flush() []byte {
	target := int(math.RoundToEven(float64(s.received) / s.speed))
	s.buffer = append(s.buffer, make([]float64, 2*s.frame+2*s.search)...)
	out := append(s.lay(), s.tail...)
	out = out[:max(0, min(len(out), target-s.produced))]
	s.buffer, s.tail = nil, make([]float64, s.hop)
	return s.emit(out)
}

func (s *Stretcher) emit(samples []float64) []byte {
	s.produced += len(samples)
	pcm := make([]byte, 2*len(samples))
	for i, sample := range samples {
		clipped := math.Max(math.MinInt16, math.Min(math.MaxInt16, math.RoundToEven(sample)))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(clipped)))
	}
	return pcm
}

// lay lays down every frame the input so far allows and returns the output
// those frames finish.
func (s *Stretcher) lay() []float64 {
	var out []float64
	for {
		end := s.base + len(s.buffer)
		if s.index == 0 {
			if end < s.frame {
				return out
			}
			// The first frame keeps its opening samples unfaded.
			out = append(out, s.buffer[:s.hop]...)
			for i := range s.hop {
				s.tail[i] = s.buffer[s.hop+i] * s.window[s.hop+i]
			}
			s.previous, s.index = 0, 1
			continue
		}
		target := s.position(s.index)
		low := max(target-s.search, 0)
		// Where the last frame would continue if the speed were 1.
		natural := s.previous + s.hop
		if max(target+s.search, natural)+s.frame > end {
			return out
		}
		template := s.buffer[natural-s.base : natural-s.base+s.frame]
		region := s.buffer[low-s.base : target+s.search+s.frame-s.base]
		position := low + s.bestOffset(region, template, target-low)
		chosen := s.buffer[position-s.base : position-s.base+s.frame]
		for i := range s.hop {
			out = append(out, s.tail[i]+chosen[i]*s.window[i])
		}
		for i := range s.hop {
			s.tail[i] = chosen[s.hop+i] * s.window[s.hop+i]
		}
		s.previous = position
		s.index++
		keep := min(position+s.hop, s.position(s.index)-s.search)
		if drop := keep - s.base; drop > stretchKeepFrames*s.frame {
			s.buffer = append([]float64(nil), s.buffer[drop:]...)
			s.base += drop
		}
	}
}

// position is where the speed puts a frame in the input.
func (s *Stretcher) position(frame int) int {
	return int(math.RoundToEven(float64(frame*s.hop) * s.speed))
}

// bestOffset is the offset in region whose frame is most like template, by
// normalized cross-correlation: searched at every second sample, then at the
// samples beside the best.
func (s *Stretcher) bestOffset(region, template []float64, fallback int) int {
	if dot(template, template, 1) < stretchSilenceMeanSquare*float64(len(template)) {
		return fallback
	}
	last := len(region) - len(template)
	best, bestScore := 0, math.Inf(-1)
	for offset := 0; offset <= last; offset += 2 {
		if score := similarity(region[offset:offset+len(template)], template, 2); score > bestScore {
			best, bestScore = offset, score
		}
	}
	refined, refinedScore := best, math.Inf(-1)
	for offset := max(best-1, 0); offset <= min(best+1, last); offset++ {
		if score := similarity(region[offset:offset+len(template)], template, 1); score > refinedScore {
			refined, refinedScore = offset, score
		}
	}
	return refined
}

func similarity(piece, template []float64, step int) float64 {
	return dot(piece, template, step) / (math.Sqrt(dot(piece, piece, step)) + stretchNormFloor)
}

func dot(a, b []float64, step int) float64 {
	sum := 0.0
	for i := 0; i < len(a); i += step {
		sum += a[i] * b[i]
	}
	return sum
}
