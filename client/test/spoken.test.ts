import { describe, expect, it } from "vitest";

import { SpokenText } from "../src/spoken.js";

const FIRST = "It is sunny today. ";
const SECOND = "Bring a hat.";
/** Twenty characters per second. */
const RATE = 0.02;

/** A reply of two sentences, the first spoken slowly and the second fast. */
function reply(): SpokenText {
  const words = new SpokenText(RATE);
  words.addWords("item_1", FIRST);
  words.addWords("item_1", SECOND);
  words.addAudio(1900);
  words.addSegment("item_1", FIRST, 0, 1900);
  words.addAudio(400);
  words.addSegment("item_1", SECOND, 1900, 2300);
  words.endAudio();
  return words;
}

const text = (words: SpokenText, playedMs: number) => words.at(playedMs).map((spoken) => spoken.text);

describe("words placed by the harness's sentences", () => {
  it("shows the first word as playback starts", () => {
    expect(text(reply(), 0)).toEqual(["It"]);
  });

  it("spreads a sentence's words over that sentence's audio", () => {
    // Half of the first sentence's 1900 ms: half of its characters, to the end of that word.
    expect(text(reply(), 950)).toEqual(["It is sunny"]);
  });

  it("keeps the next sentence back until its audio starts, however fast or slow the one before was", () => {
    // Spread over the whole reply, "Bring" would show after 1400 ms.
    expect(text(reply(), 1800)).toEqual(["It is sunny today."]);
    expect(text(reply(), 1900)).toEqual(["It is sunny today. Bring"]);
  });

  it("shows everything once the audio was played", () => {
    expect(text(reply(), 2300)).toEqual([FIRST + SECOND]);
    expect(text(reply(), 9000)).toEqual([FIRST + SECOND]);
  });

  it("never shows less as playback goes on", () => {
    const words = reply();
    let last = 0;
    for (let played = 0; played <= 2300; played += 25) {
      const shown = text(words, played).join("").length;
      expect(shown).toBeGreaterThanOrEqual(last);
      last = shown;
    }
  });

  it("measures the rate the reply was spoken at", () => {
    expect(reply().rate).toBeCloseTo((FIRST.length + SECOND.length) / 2300);
  });
});

describe("a pause between two sentences", () => {
  /** The second sentence's audio starts 400 ms after the first one's ends. */
  function paused(): SpokenText {
    const words = new SpokenText(RATE);
    words.addWords("item_1", FIRST + SECOND);
    words.addAudio(2700);
    words.addSegment("item_1", FIRST, 0, 1900);
    words.addSegment("item_1", SECOND, 2300, 2700);
    words.endAudio();
    return words;
  }

  it("shows none of the next sentence's words", () => {
    expect(text(paused(), 1900)).toEqual([FIRST]);
    expect(text(paused(), 2299)).toEqual([FIRST]);
  });

  it("ends when the next sentence's audio starts", () => {
    expect(text(paused(), 2300)).toEqual(["It is sunny today. Bring"]);
    expect(text(paused(), 2700)).toEqual([FIRST + SECOND]);
  });
});

describe("words of a sentence that is still being synthesized", () => {
  it("follow the assumed rate from the end of the last known sentence", () => {
    const words = new SpokenText(RATE);
    words.addWords("item_1", FIRST + SECOND);
    words.addAudio(1900);
    words.addSegment("item_1", FIRST, 0, 1900);
    words.addAudio(300);
    // 100 ms into the second sentence at 20 characters per second: 2 characters, inside "Bring".
    expect(text(words, 2000)).toEqual(["It is sunny today. Bring"]);
    // 300 ms: 6 characters, inside "a".
    expect(text(words, 2200)).toEqual(["It is sunny today. Bring a"]);
  });

  it("are not shown ahead of the audio that has arrived", () => {
    const words = new SpokenText(RATE);
    words.addWords("item_1", FIRST + SECOND);
    words.addAudio(1900);
    words.addSegment("item_1", FIRST, 0, 1900);
    words.addAudio(50);
    expect(text(words, 5000)).toEqual(["It is sunny today. Bring"]);
  });
});

describe("a harness that names no sentences", () => {
  it("is followed at the assumed rate while audio arrives", () => {
    const words = new SpokenText(RATE);
    words.addWords("item_1", FIRST + SECOND);
    words.addAudio(2000);
    // 500 ms at 20 characters per second: 10 characters, inside "sunny".
    expect(text(words, 500)).toEqual(["It is sunny"]);
    expect(words.rate).toBeUndefined();
  });

  it("has its words spread over the whole audio once that has arrived", () => {
    const words = new SpokenText(RATE);
    words.addWords("item_1", FIRST + SECOND);
    words.addAudio(3100);
    words.endAudio();
    // A tenth of the audio: 3 of 31 characters, inside "is".
    expect(text(words, 310)).toEqual(["It is"]);
    expect(text(words, 3100)).toEqual([FIRST + SECOND]);
    expect(words.rate).toBeCloseTo(31 / 3100);
  });
});

describe("a reply of several items", () => {
  it("goes on to the next item's words when the first was played", () => {
    const words = new SpokenText(RATE);
    words.addWords("item_1", "Let me look.");
    words.addAudio(600);
    words.addSegment("item_1", "Let me look.", 0, 600);
    words.addWords("item_3", "You have two notes.");
    words.addAudio(900);
    expect(words.at(300)).toEqual([{ item_id: "item_1", text: "Let me" }]);
    // 200 ms into the second item's audio: 4 characters, inside "have".
    expect(words.at(800)).toEqual([
      { item_id: "item_1", text: "Let me look." },
      { item_id: "item_3", text: "You have" },
    ]);
  });
});

describe("a sentence whose words are not in the transcript as sent", () => {
  it("is placed after the words placed before it", () => {
    const words = new SpokenText(RATE);
    words.addWords("item_1", FIRST + SECOND);
    words.addAudio(2300);
    words.addSegment("item_1", "It is sunny today!  ", 0, 1900);
    words.addSegment("item_1", SECOND, 1900, 2300);
    words.endAudio();
    expect(text(words, 2300)).toEqual([FIRST + SECOND]);
    expect(text(words, 1900)).toEqual(["It is sunny today. Bring"]);
  });
});
