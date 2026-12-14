package speech

import (
	"slices"
	"strings"
	"testing"
)

func chunksOf(text string, step int) []string {
	var chunker Chunker
	var out []string
	runes := []rune(text)
	for i := 0; i < len(runes); i += step {
		out = append(out, chunker.Feed(string(runes[i:min(i+step, len(runes))]))...)
	}
	return append(out, chunker.Flush()...)
}

func TestSentencesSplitOnlyWhenFinished(t *testing.T) {
	text := "It's 3.14 for Dr. Smith, e.g. today. Really? Yes! Done"
	want := []string{"It's 3.14 for Dr. Smith, e.g. today. ", "Really? Yes! ", "Done"}
	if got := chunksOf(text, 3); !slices.Equal(got, want) {
		t.Fatalf("chunks %q, want %q", got, want)
	}
	if got := strings.Join(chunksOf(text, 1), ""); got != text {
		t.Fatalf("chunks rejoin to %q", got)
	}
}

func TestNothingIsReturnedBeforeTheSentenceEnds(t *testing.T) {
	var chunker Chunker
	if got := chunker.Feed("The capital of Australia is Canberra."); got != nil {
		t.Fatalf("returned %q before whitespace followed the sentence", got)
	}
	if got := chunker.Feed(" It"); !slices.Equal(got, []string{"The capital of Australia is Canberra. "}) {
		t.Fatalf("returned %q", got)
	}
}

func TestLongTextWithoutPunctuationIsCutAtAWord(t *testing.T) {
	text := strings.Repeat("word ", 120)
	parts := chunksOf(text, 3)
	if len(parts) < 2 || strings.Join(parts, "") != text {
		t.Fatalf("%d parts that rejoin to the text: %v", len(parts), strings.Join(parts, "") == text)
	}
	for _, part := range parts {
		if len([]rune(part)) > maxChunkRunes || !strings.HasSuffix(part, " ") {
			t.Fatalf("part %q is too long or cut inside a word", part)
		}
	}
}

func TestChunksCountRunesNotBytes(t *testing.T) {
	text := "Ça coûte très cher à Zürich. Dès demain, ça ira mieux! Fin"
	want := []string{"Ça coûte très cher à Zürich. ", "Dès demain, ça ira mieux! ", "Fin"}
	if got := chunksOf(text, 2); !slices.Equal(got, want) {
		t.Fatalf("chunks %q, want %q", got, want)
	}
}

func TestSpeakableRemovesMarkup(t *testing.T) {
	if got := Speakable("**Bold** and `code`\n# Title [link](http://x)"); got != "Bold and code Title link" {
		t.Fatalf("speakable text %q", got)
	}
	if HasSpeech("... !") || !HasSpeech("ok.") {
		t.Fatal("punctuation alone is not speech, and a word is")
	}
}

func spoken(parts ...Chunk) []Chunk { return parts }

func TestFullyPlayedChunksAreKeptWhole(t *testing.T) {
	heard := HeardText(spoken(Chunk{Text: "One two. ", Samples: 1000, Complete: true}, Chunk{Text: "Three four.", Samples: 1000, Complete: true}), 2000, 0, DefaultSamplesPerRune)
	if heard != (Heard{Text: "One two. Three four.", Complete: true}) {
		t.Fatalf("heard %+v", heard)
	}
}

func TestNothingPlayedMeansNothingHeard(t *testing.T) {
	heard := HeardText(spoken(Chunk{Text: "One two. ", Samples: 1000, Complete: true}), 0, 0, DefaultSamplesPerRune)
	if heard != (Heard{}) {
		t.Fatalf("heard %+v", heard)
	}
}

func TestPartlyPlayedChunkIsCutByDurationAtAWord(t *testing.T) {
	heard := HeardText(spoken(Chunk{Text: "One two. ", Samples: 1000, Complete: true}, Chunk{Text: "alpha beta gamma delta", Samples: 2200, Complete: true}), 1000+1100, 0, DefaultSamplesPerRune)
	if heard != (Heard{Text: "One two. alpha beta", Estimated: true}) {
		t.Fatalf("heard %+v", heard)
	}
}

func TestThePauseBeforeASentenceHoldsNoneOfItsWords(t *testing.T) {
	// The second sentence's audio starts with 400 samples of silence.
	chunks := spoken(Chunk{Text: "One two. ", Samples: 1000, Complete: true}, Chunk{Text: "alpha beta gamma delta", Samples: 2600, Lead: 400, Complete: true})
	if heard := HeardText(chunks, 1000+300, 0, DefaultSamplesPerRune); heard.Text != "One two." {
		t.Fatalf("inside the pause: heard %+v", heard)
	}
	// Half of what follows the pause is half of the words, as without one.
	if heard := HeardText(chunks, 1000+400+1100, 0, DefaultSamplesPerRune); heard != (Heard{Text: "One two. alpha beta", Estimated: true}) {
		t.Fatalf("heard %+v", heard)
	}
}

func TestUnfinishedSynthesisNeverCountsAsFullyHeard(t *testing.T) {
	heard := HeardText(spoken(Chunk{Text: "alpha beta gamma delta", Samples: 800}), 800, 0, 100)
	if heard != (Heard{Text: "alpha", Estimated: true}) {
		t.Fatalf("heard %+v", heard)
	}
}

func TestLaterRoundStartsAtItsOffset(t *testing.T) {
	second := spoken(Chunk{Round: 1, Text: "Later words here.", Samples: 1000, Complete: true})
	if heard := HeardText(second, 900, 1000, DefaultSamplesPerRune); heard.Text != "" {
		t.Fatalf("heard %q before the round's audio began", heard.Text)
	}
	if heard := HeardText(second, 2000, 1000, DefaultSamplesPerRune); !heard.Complete {
		t.Fatalf("heard %+v", heard)
	}
}
