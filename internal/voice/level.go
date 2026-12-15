package voice

import (
	"encoding/binary"
	"math"
)

const (
	// GainAuto is the gain control that finds one gain for the audio of a
	// session.
	GainAuto = "auto"

	// levelTarget is how loud the sound in the audio is brought to be, as
	// its mean level in decibels of full scale, and maxGain the most the
	// audio is raised by.
	levelTarget = -25.0
	maxGain     = 24.0
	// Audio counts as sound, and not as the noise of the room, from standOut
	// decibels above that noise. The noise is the quietest audio of late:
	// its estimate rises by noiseRise decibels a second until audio is that
	// quiet again.
	standOut  = 10.0
	noiseRise = 1.0
	// The level of the sound is its mean over levelSeconds of it, and a gain
	// is set once firstSeconds of it were heard.
	levelSeconds = 4.0
	firstSeconds = 0.5
	// The gain rises by gainRise decibels a second and falls by gainFall.
	gainRise = 6.0
	gainFall = 12.0

	fullScale = 1 << 15
	// quietest is the level of audio that is all zeros.
	quietest = -100.0
)

// leveler raises the audio of a quiet microphone, with one gain that follows
// slowly how loud the sound in the audio is: the people far from a
// microphone stay quieter than those near it. It never lowers audio, and it
// lowers its gain rather than let a sample pass full scale.
type leveler struct {
	started bool
	// noise is the level of the quietest audio of late, sound the mean level
	// of what stood out of it, and heard the seconds of sound that mean is
	// over.
	noise, sound, heard float64
	// gain is what the audio is raised by, in decibels.
	gain float64
}

// apply raises 16-bit samples in place.
func (l *leveler) apply(pcm []byte) {
	count := len(pcm) / 2
	if count == 0 {
		return
	}
	var energy float64
	peak := 0
	for index := range count {
		sample := int(int16(binary.LittleEndian.Uint16(pcm[2*index:])))
		energy += float64(sample) * float64(sample)
		peak = max(peak, sample, -sample)
	}
	level := quietest
	if energy > 0 {
		level = max(quietest, 10*math.Log10(energy/float64(count)/(fullScale*fullScale)))
	}
	seconds := float64(count) / InputSampleRate
	if !l.started || level < l.noise {
		l.started, l.noise = true, level
	} else {
		l.noise = min(level, l.noise+noiseRise*seconds)
	}
	if level >= l.noise+standOut {
		l.heard = min(levelSeconds, l.heard+seconds)
		l.sound += (level - l.sound) * min(1, seconds/l.heard)
	}
	wanted := 0.0
	if l.heard >= firstSeconds {
		wanted = min(maxGain, max(0, levelTarget-l.sound))
	}
	if wanted > l.gain {
		l.gain = min(wanted, l.gain+gainRise*seconds)
	} else {
		l.gain = max(wanted, l.gain-gainFall*seconds)
	}
	if peak > 0 {
		l.gain = max(0, min(l.gain, 20*math.Log10(float64(fullScale-1)/float64(peak))))
	}
	if l.gain == 0 {
		return
	}
	factor := math.Pow(10, l.gain/20)
	for index := range count {
		sample := float64(int16(binary.LittleEndian.Uint16(pcm[2*index:])))
		raised := int(math.Round(sample * factor))
		binary.LittleEndian.PutUint16(pcm[2*index:], uint16(int16(min(fullScale-1, max(-fullScale, raised)))))
	}
}
