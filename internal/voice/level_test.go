package voice

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// A chunk as a client sends it.
const chunk = 40 * time.Millisecond

// hiss returns a chunk of noise at a level in decibels of full scale.
func hiss(random *rand.Rand, level float64) []byte {
	pcm := make([]byte, 2*samplesIn(chunk))
	// Noise that is even between two bounds has their third as its mean square.
	reach := fullScale * math.Pow(10, level/20) * math.Sqrt(3)
	for index := 0; index < len(pcm); index += 2 {
		binary.LittleEndian.PutUint16(pcm[index:], uint16(int16(math.Round((2*random.Float64()-1)*reach))))
	}
	return pcm
}

// levelOf is the level of audio in decibels of full scale, and its highest sample.
func levelOf(pcm []byte) (level float64, peak int) {
	var energy float64
	for index := 0; index < len(pcm); index += 2 {
		sample := int(int16(binary.LittleEndian.Uint16(pcm[index:])))
		energy += float64(sample) * float64(sample)
		peak = max(peak, sample, -sample)
	}
	return 10 * math.Log10(energy/float64(len(pcm)/2)/(fullScale*fullScale)), peak
}

// talk passes seconds of a meeting through a leveler: a second of sound at
// one level, then half a second of the room at another, again and again. It
// returns the last second of sound and the last of the room as they came out.
func talk(l *leveler, seconds int, sound, room float64) (said, quiet []byte) {
	random := rand.New(rand.NewPCG(1, 2))
	for range seconds {
		said, quiet = nil, nil
		for range int(time.Second / chunk) {
			pcm := hiss(random, sound)
			l.apply(pcm)
			said = append(said, pcm...)
		}
		for range int(time.Second / chunk / 2) {
			pcm := hiss(random, room)
			l.apply(pcm)
			quiet = append(quiet, pcm...)
		}
	}
	return said, quiet
}

func TestAQuietMicrophoneIsRaisedAndALoudOneLeftAsItIs(t *testing.T) {
	const tolerance = 1.5
	// People 20 dB under the target, in a room 25 dB quieter than they are.
	var far leveler
	said, room := talk(&far, 12, levelTarget-20, levelTarget-45)
	if level, _ := levelOf(said); math.Abs(level-levelTarget) > tolerance {
		t.Fatalf("the sound came out at %.1f dB, want %v", level, levelTarget)
	}
	// The room is raised with them: the gain is one for all the audio.
	if level, _ := levelOf(room); math.Abs(level-(levelTarget-25)) > tolerance {
		t.Fatalf("the room came out at %.1f dB, want %v", level, levelTarget-25)
	}

	// Farther than the gain reaches: raised by all of it and no more.
	var farther leveler
	said, _ = talk(&farther, 15, levelTarget-maxGain-10, levelTarget-maxGain-35)
	if level, _ := levelOf(said); math.Abs(level-(levelTarget-10)) > tolerance {
		t.Fatalf("sound beyond the gain's reach came out at %.1f dB, want %v", level, levelTarget-10)
	}

	// A microphone that is loud enough comes out sample for sample.
	var near leveler
	random, same := rand.New(rand.NewPCG(1, 2)), rand.New(rand.NewPCG(1, 2))
	for range 200 {
		level := levelTarget + 5
		if random.IntN(3) == 0 {
			level = levelTarget - 40
		}
		same.IntN(3)
		pcm, sent := hiss(random, level), hiss(same, level)
		near.apply(pcm)
		if !bytes.Equal(pcm, sent) {
			t.Fatalf("audio at %v dB was changed (gain %v)", level, near.gain)
		}
	}
}

func TestTheGainGivesWayToALoudVoiceBeforeASamplePassesFullScale(t *testing.T) {
	var l leveler
	talk(&l, 12, levelTarget-20, levelTarget-45)
	if l.gain < 15 {
		t.Fatalf("the gain is %.1f dB after quiet speech", l.gain)
	}
	// Someone next to the microphone: peaks at half of full scale.
	loud := hiss(rand.New(rand.NewPCG(3, 4)), -12)
	sent := slices.Clone(loud)
	_, before := levelOf(sent)
	l.apply(loud)
	_, after := levelOf(loud)
	if after >= fullScale || after < fullScale*9/10 {
		t.Fatalf("a peak of %d came out as %d", before, after)
	}
	// One gain for the chunk: no sample was cut off.
	ratio := float64(after) / float64(before)
	for index := 0; index < len(sent); index += 2 {
		in, out := float64(int16(binary.LittleEndian.Uint16(sent[index:]))), float64(int16(binary.LittleEndian.Uint16(loud[index:])))
		if math.Abs(out-in*ratio) > 2 {
			t.Fatalf("sample %d: %v came out as %v, not %v times it", index/2, in, out, ratio)
		}
	}
}

func TestASessionRaisesQuietAudioWhenItsSettingsSay(t *testing.T) {
	up := &stubUpstream{}
	c := newClient(t, up, `{"audio":{"input":{"turn_detection":null,"gain_control":{"type":"auto"}}}}`)
	if set := c.next(ServerSessionCreated, 1).Session.Audio.Input.GainControl; set == nil || set.Type != GainAuto {
		t.Fatalf("the session opened with the gain control %+v", set)
	}
	// Three seconds of people far from the microphone, after a moment of the room.
	random := rand.New(rand.NewPCG(5, 6))
	hear := func(level float64) (sent, heard int) {
		pcm := hiss(random, level)
		_, sent = levelOf(pcm)
		c.send(ClientAudioAppend, ClientEvent{Audio: pcm})
		up.mu.Lock()
		defer up.mu.Unlock()
		return sent, up.transcriber.peak
	}
	for range 5 {
		hear(levelTarget - 45)
	}
	var sent, heard int
	for range int(3 * time.Second / chunk) {
		sent, heard = hear(levelTarget - 20)
	}
	if heard < 4*sent {
		t.Fatalf("the recognizer was given a peak of %d for one of %d", heard, sent)
	}

	c.update(`{"audio":{"input":{"gain_control":null}}}`)
	if set := c.next(ServerSessionUpdated, 1).Session.Audio.Input.GainControl; set != nil {
		t.Fatalf("the gain control stayed %+v", set)
	}
	if sent, heard = hear(levelTarget - 20); heard != sent {
		t.Fatalf("without the setting the recognizer was given a peak of %d for one of %d", heard, sent)
	}
}
