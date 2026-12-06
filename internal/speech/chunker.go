// Package speech holds what turns a model's reply into spoken audio and back
// into the text a listener heard: sentence chunks, the text a voice can read,
// playback speed, and how much of a reply was played.
package speech

import (
	"regexp"
	"strings"
	"unicode"
)

const (
	// A chunk longer than maxChunkRunes is cut at a word so speech starts
	// before a long unpunctuated passage ends.
	maxChunkRunes = 240
	// A sentence shorter than minChunkRunes waits for the next one, since a
	// voice reads very short requests poorly.
	minChunkRunes = 12
	terminators   = ".!?…"
	closers       = "\"')]”’"
)

var abbreviations = map[string]bool{
	"mr": true, "mrs": true, "ms": true, "dr": true, "st": true, "vs": true, "etc": true,
	"e.g": true, "i.e": true, "no": true, "prof": true, "sr": true, "jr": true, "approx": true,
}

// Chunker splits a reply that arrives in pieces into sentences, each returned
// once whitespace after its terminator shows it has ended.
type Chunker struct {
	buffer []rune
}

// Feed adds reply text and returns the sentences it completes.
func (c *Chunker) Feed(delta string) []string {
	c.buffer = append(c.buffer, []rune(delta)...)
	var chunks []string
	for {
		cut := c.boundary()
		if cut < 0 {
			return chunks
		}
		chunk := string(c.buffer[:cut])
		c.buffer = c.buffer[cut:]
		if strings.TrimSpace(chunk) != "" {
			chunks = append(chunks, chunk)
		}
	}
}

// Flush returns the text left once the reply has ended.
func (c *Chunker) Flush() []string {
	chunk := string(c.buffer)
	c.buffer = nil
	if strings.TrimSpace(chunk) == "" {
		return nil
	}
	return []string{chunk}
}

// boundary is where the first finished chunk ends, or -1.
func (c *Chunker) boundary() int {
	text := c.buffer
	for index := 0; index < len(text); {
		char := text[index]
		if char == '\n' && strings.TrimSpace(string(text[:index])) != "" {
			return index + 1
		}
		if !strings.ContainsRune(terminators, char) {
			index++
			continue
		}
		end := index + 1
		for end < len(text) && (strings.ContainsRune(terminators, text[end]) || strings.ContainsRune(closers, text[end])) {
			end++
		}
		if end < len(text) && unicode.IsSpace(text[end]) &&
			len([]rune(strings.TrimSpace(string(text[:end])))) >= minChunkRunes && !abbreviated(text, index) {
			return end + 1
		}
		index = end
	}
	if len(text) <= maxChunkRunes {
		return -1
	}
	window := string(text[:maxChunkRunes])
	for _, marks := range []string{",;:", " "} {
		if cut := strings.LastIndexAny(window, marks); cut >= 0 {
			if runes := len([]rune(window[:cut])); runes > maxChunkRunes/3 {
				return runes + 1
			}
		}
	}
	return maxChunkRunes
}

// abbreviated reports whether the period at index ends an abbreviation or an
// initial instead of a sentence.
func abbreviated(text []rune, index int) bool {
	if text[index] != '.' {
		return false
	}
	start := index
	for start > 0 && (text[start-1] == '.' || isASCIILetter(text[start-1])) {
		start--
	}
	token := string(text[start:index])
	if token == "" {
		return false
	}
	return abbreviations[strings.ToLower(token)] || (len(token) == 1 && unicode.IsUpper(rune(token[0])))
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

var (
	markdownLink   = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	markdownMarkup = regexp.MustCompile("[*_`#>|~]+")
	whitespaceRun  = regexp.MustCompile(`\s+`)
)

// Speakable is reply text without the Markdown a voice would read out.
func Speakable(text string) string {
	text = markdownLink.ReplaceAllString(text, "$1")
	text = markdownMarkup.ReplaceAllString(text, "")
	return strings.TrimSpace(whitespaceRun.ReplaceAllString(text, " "))
}

// HasSpeech reports whether a voice has anything to say for the text.
func HasSpeech(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) })
}
