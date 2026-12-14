package speech

import "strings"

// DefaultSamplesPerRune estimates the audio a rune takes when a chunk's
// synthesis was cut short and its full length is unknown.
const DefaultSamplesPerRune = 1600.0

// Chunk is one sentence of a reply and the audio synthesized for it.
type Chunk struct {
	Round int
	Text  string
	// Samples is the chunk's audio, Lead the silence at its start: the
	// pause after the sentence before it.
	Samples  int
	Lead     int
	Complete bool
}

// Heard is the part of a reply's text that playback covered.
type Heard struct {
	Text string
	// Complete is set when every chunk was played to its end.
	Complete bool
	// Estimated is set when a chunk was cut by its played duration, which
	// is not aligned to its words.
	Estimated bool
}

// HeardText is the text of chunks, in order, that played samples of reply
// audio cover. first is the offset in the reply's audio where the first chunk
// starts. A chunk played to its end is kept whole. A chunk played in part is
// cut in proportion to its played duration, back to a whole word.
func HeardText(chunks []Chunk, played, first int, samplesPerRune float64) Heard {
	var parts []string
	position := first
	heard := Heard{Complete: len(chunks) > 0}
	for _, chunk := range chunks {
		end := position + chunk.Samples
		if chunk.Complete && played >= end && played > 0 {
			parts = append(parts, chunk.Text)
			position = end
			continue
		}
		heard.Complete = false
		covered := played - position - chunk.Lead
		if covered > 0 && chunk.Samples > chunk.Lead {
			total := float64(chunk.Samples - chunk.Lead)
			if !chunk.Complete {
				total = max(total, float64(len([]rune(chunk.Text)))*samplesPerRune)
			}
			if cut := cutToWord(strings.TrimSpace(chunk.Text), min(1, float64(covered)/total)); cut != "" {
				lead := chunk.Text[:len(chunk.Text)-len(strings.TrimLeft(chunk.Text, " \t\r\n"))]
				parts = append(parts, lead+cut)
				heard.Estimated = true
			}
		}
		break
	}
	heard.Text = strings.TrimSpace(strings.Join(parts, ""))
	return heard
}

// cutToWord keeps the leading share of text, ending on a whole word.
func cutToWord(text string, share float64) string {
	runes := []rune(text)
	cut := string(runes[:int(float64(len(runes))*share)])
	if len([]rune(cut)) < len(runes) {
		space := strings.LastIndex(cut, " ")
		if space < 0 {
			return ""
		}
		cut = cut[:space]
	}
	return strings.TrimRight(cut, " ,;:-")
}
