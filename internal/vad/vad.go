// Package vad tells speech from other sound. It runs Silero VAD (version 6.3,
// MIT license) on 16 kHz audio: weights.py takes the weights from the
// project's ONNX file, and this package computes the same network without a
// model runtime.
package vad

import (
	_ "embed"
	"encoding/binary"
	"math"
)

const (
	// SampleRate is the rate of the audio a detector reads.
	SampleRate = 16000
	// Window is how many samples a detector scores at a time.
	Window = 512

	// The network reads a window after the last samples of the one before.
	carried = 64
	// It turns them into spectra of bins magnitudes, frames of them a window.
	frameSize = 256
	frameStep = 128
	bins      = frameSize/2 + 1
	frames    = (carried+Window+carried-frameSize)/frameStep + 1
	// Four convolutions over three spectra each bring a window down to one
	// vector of size hidden, the input and state size of an LSTM cell.
	taps   = 3
	wide   = 128
	narrow = 64
	hidden = 128
)

//go:embed silero_vad_16k.f32
var packed []byte

// The network's tensors, in the order weights.py writes them.
var (
	basis   = unpack(2 * bins * frameSize)
	conv0   = unpack(wide * bins * taps)
	bias0   = unpack(wide)
	conv1   = unpack(narrow * wide * taps)
	bias1   = unpack(narrow)
	conv2   = unpack(narrow * narrow * taps)
	bias2   = unpack(narrow)
	conv3   = unpack(hidden * narrow * taps)
	bias3   = unpack(hidden)
	inputs  = unpack(4 * hidden * hidden)
	states  = unpack(4 * hidden * hidden)
	biasIn  = unpack(4 * hidden)
	biasOut = unpack(4 * hidden)
	final   = unpack(hidden)
	finalB  = unpack(1)
)

// unpack takes the next count numbers of the weights.
func unpack(count int) []float32 {
	numbers := make([]float32, count)
	for index := range numbers {
		numbers[index] = math.Float32frombits(binary.LittleEndian.Uint32(packed[4*index:]))
	}
	packed = packed[4*count:]
	return numbers
}

// Detector scores one stream of audio. It remembers what it heard, so a
// stream's windows must come in order.
type Detector struct {
	// tail holds the last samples of the window before.
	tail [carried]float32
	// output and cell are the LSTM's state.
	output [hidden]float32
	cell   [hidden]float32
}

// Reset forgets the stream so far.
func (d *Detector) Reset() { *d = Detector{} }

// Probability returns how likely the next Window samples of the stream are
// speech.
func (d *Detector) Probability(window []int16) float32 {
	if len(window) != Window {
		panic("vad: a window holds 512 samples")
	}
	// The window after the tail of the one before, then its own end mirrored.
	var signal [carried + Window + carried]float32
	copy(signal[:], d.tail[:])
	for index, sample := range window {
		signal[carried+index] = float32(sample) / 32768
	}
	last := carried + Window - 1
	for index := range carried {
		signal[last+1+index] = signal[last-1-index]
	}
	copy(d.tail[:], signal[Window:carried+Window])

	// Magnitude spectra: the basis holds a real and an imaginary row a bin.
	var spectra [bins][frames]float32
	for bin := range bins {
		real, imaginary := basis[bin*frameSize:][:frameSize], basis[(bins+bin)*frameSize:][:frameSize]
		for frame := range frames {
			samples := signal[frame*frameStep:][:frameSize]
			var re, im float32
			for index, sample := range samples {
				re += real[index] * sample
				im += imaginary[index] * sample
			}
			spectra[bin][frame] = float32(math.Sqrt(float64(re*re + im*im)))
		}
	}

	// The convolutions pad a side with one zero. The second and third step
	// by two, so four spectra become two vectors and then one.
	var first [wide][frames]float32
	for out := range wide {
		sum := [frames]float32{bias0[out], bias0[out], bias0[out], bias0[out]}
		for in := range bins {
			weight, x := conv0[(out*bins+in)*taps:][:taps], &spectra[in]
			sum[0] += weight[1]*x[0] + weight[2]*x[1]
			sum[1] += weight[0]*x[0] + weight[1]*x[1] + weight[2]*x[2]
			sum[2] += weight[0]*x[1] + weight[1]*x[2] + weight[2]*x[3]
			sum[3] += weight[0]*x[2] + weight[1]*x[3]
		}
		for frame := range frames {
			first[out][frame] = max(sum[frame], 0)
		}
	}
	var second [narrow][2]float32
	for out := range narrow {
		sum := [2]float32{bias1[out], bias1[out]}
		for in := range wide {
			weight, x := conv1[(out*wide+in)*taps:][:taps], &first[in]
			sum[0] += weight[1]*x[0] + weight[2]*x[1]
			sum[1] += weight[0]*x[1] + weight[1]*x[2] + weight[2]*x[3]
		}
		second[out] = [2]float32{max(sum[0], 0), max(sum[1], 0)}
	}
	var third [narrow]float32
	for out := range narrow {
		sum := bias2[out]
		for in := range narrow {
			weight := conv2[(out*narrow+in)*taps:][:taps]
			sum += weight[1]*second[in][0] + weight[2]*second[in][1]
		}
		third[out] = max(sum, 0)
	}
	var features [hidden]float32
	for out := range hidden {
		sum := bias3[out]
		for in := range narrow {
			sum += conv3[(out*narrow+in)*taps+1] * third[in]
		}
		features[out] = max(sum, 0)
	}

	// One step of the LSTM, its gates in the order input, forget, cell,
	// output.
	var gates [4 * hidden]float32
	for gate := range gates {
		sum := biasIn[gate] + biasOut[gate]
		fromInput, fromState := inputs[gate*hidden:][:hidden], states[gate*hidden:][:hidden]
		for index := range hidden {
			sum += fromInput[index]*features[index] + fromState[index]*d.output[index]
		}
		gates[gate] = sum
	}
	logit := finalB[0]
	for index := range hidden {
		input, forget := sigmoid(gates[index]), sigmoid(gates[hidden+index])
		candidate, output := tanh(gates[2*hidden+index]), sigmoid(gates[3*hidden+index])
		d.cell[index] = forget*d.cell[index] + input*candidate
		d.output[index] = output * tanh(d.cell[index])
		logit += final[index] * max(d.output[index], 0)
	}
	return sigmoid(logit)
}

func sigmoid(x float32) float32 { return float32(1 / (1 + math.Exp(-float64(x)))) }

func tanh(x float32) float32 { return float32(math.Tanh(float64(x))) }
