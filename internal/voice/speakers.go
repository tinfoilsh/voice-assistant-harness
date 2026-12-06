package voice

import (
	"cmp"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// speakerWait is how long a turn whose words are known waits for its
	// speakers.
	speakerWait = 400 * time.Millisecond
	// A turn names a speaker who spoke for minSpeakerSeconds of it and for
	// minSpeakerShare of the time of the one who spoke most.
	minSpeakerSeconds = 0.3
	minSpeakerShare   = 0.25

	speakerInstructions = "The people near you are told apart by their voices. A line of a user message starts with who " +
		"said it, such as \"Speaker 1:\", numbered in the order they first spoke. A number can be wrong, and a line " +
		"without one could not be attributed. Never read these labels aloud."

	noDiarizer = "this service has no diarizer"
)

// speakerPrefix matches what speakerLabel puts in front of a line.
var speakerPrefix = regexp.MustCompile(`^Speakers? [0-9]+(?:(?:, [0-9]+)* and [0-9]+)?: `)

// heardSpeakers returns who spoke in a turn, the one who spoke most first,
// from how long each speaker spoke in its stretches.
func heardSpeakers(stretches []Voices) []int {
	var seconds []float64
	for _, stretch := range stretches {
		for speaker, spoken := range stretch.Seconds {
			if speaker >= len(seconds) {
				seconds = append(seconds, make([]float64, speaker+1-len(seconds))...)
			}
			seconds[speaker] += spoken
		}
	}
	if len(seconds) == 0 {
		return nil
	}
	least := max(minSpeakerSeconds, minSpeakerShare*slices.Max(seconds))
	var speakers []int
	for speaker, spoken := range seconds {
		if spoken >= least {
			speakers = append(speakers, speaker+1)
		}
	}
	slices.SortStableFunc(speakers, func(a, b int) int { return cmp.Compare(seconds[b-1], seconds[a-1]) })
	return speakers
}

// speakerLabel is what a line of the conversation starts with for its
// speakers: "Speaker 2: " or "Speakers 2, 1 and 3: ".
func speakerLabel(speakers []int) string {
	switch len(speakers) {
	case 0:
		return ""
	case 1:
		return "Speaker " + strconv.Itoa(speakers[0]) + ": "
	}
	numbers := make([]string, len(speakers))
	for index, speaker := range speakers {
		numbers[index] = strconv.Itoa(speaker)
	}
	last := len(numbers) - 1
	return "Speakers " + strings.Join(numbers[:last], ", ") + " and " + numbers[last] + ": "
}
