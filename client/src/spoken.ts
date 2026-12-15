/**
 * Speech rate assumed for words whose place in the audio is not known,
 * until a reply has shown the voice's own rate. Characters per second at
 * speed 1.
 */
export const DEFAULT_CHARS_PER_SECOND = 17;

/** The words of one item of a reply that playback has reached. */
export interface Spoken {
  item_id: string;
  text: string;
}

interface Words {
  id: string;
  text: string;
  /** Characters from the start whose place in the audio is known. */
  placed: number;
}

interface Segment {
  words: Words;
  from: number;
  to: number;
  startMs: number;
  endMs: number;
}

/**
 * Follows one reply and tells which of its words playback has reached. A
 * reply's words arrive ahead of its audio. The harness tells where each
 * sentence's audio is once the sentence is synthesized; inside a sentence,
 * and for audio no sentence is known for yet, the words are spread evenly.
 */
export class SpokenText {
  private readonly items: Words[] = [];
  private readonly segments: Segment[] = [];
  private readonly charsPerMs: number;
  private audioMs = 0;
  private audioDone = false;

  /** `charsPerMs`: the rate for words whose place in the audio is not known yet. */
  constructor(charsPerMs: number) {
    this.charsPerMs = charsPerMs;
  }

  /** Words of an item, as `response.output_audio_transcript.delta` brings them. */
  addWords(item: string, delta: string): void {
    this.wordsOf(item).text += delta;
  }

  /** Audio of the reply that arrived, in milliseconds. */
  addAudio(ms: number): void {
    this.audioMs += ms;
  }

  /** A sentence of an item and the place of its audio, as `response.output_audio_sentence.done` tells them. */
  addSegment(item: string, text: string, startMs: number, endMs: number): void {
    const words = this.wordsOf(item);
    const found = words.text.indexOf(text, words.placed);
    const from = found < 0 ? words.placed : found;
    const to = Math.min(words.text.length, from + text.length);
    words.placed = to;
    this.segments.push({ words, from, to, startMs, endMs });
  }

  /** No more audio follows. */
  endAudio(): void {
    this.audioDone = true;
  }

  /** The rate this reply was spoken at, in characters per millisecond, once enough of it is known. */
  get rate(): number | undefined {
    const placed = this.segments.reduce((sum, segment) => sum + segment.to - segment.from, 0);
    const known = this.segments.reduce((sum, segment) => sum + segment.endMs - segment.startMs, 0);
    if (known > 0 && placed > 0) return placed / known;
    const all = this.items.reduce((sum, words) => sum + words.text.length, 0);
    return this.audioDone && this.audioMs > 0 && all > 0 ? all / this.audioMs : undefined;
  }

  /** The words of each item that `playedMs` of the reply's audio have reached, the word under way included. */
  at(playedMs: number): Spoken[] {
    const reached = new Map<Words, number>();
    // Items whose last word reached was said to its end: the next word has not begun.
    const ended = new Set<Words>();
    let knownMs = 0;
    for (const segment of this.segments) {
      knownMs = Math.max(knownMs, segment.endMs);
      if (playedMs < segment.startMs) continue;
      const share = segment.endMs > segment.startMs ? Math.min(1, (playedMs - segment.startMs) / (segment.endMs - segment.startMs)) : 1;
      reached.set(segment.words, segment.from + Math.floor((segment.to - segment.from) * share));
      // Between two sentences the harness leaves a pause that belongs to neither.
      if (share === 1) ended.add(segment.words);
      else ended.delete(segment.words);
    }
    // Audio after the last known sentence: the words not placed yet, at the
    // assumed rate while audio still arrives, spread over it once it has.
    const sinceKnown = Math.min(playedMs, this.audioMs) - knownMs;
    if (sinceKnown >= 0 && (this.segments.length === 0 || playedMs >= knownMs)) {
      const open = this.items.reduce((sum, words) => sum + words.text.length - words.placed, 0);
      const rate = this.audioDone && this.audioMs > knownMs ? open / (this.audioMs - knownMs) : this.charsPerMs;
      let chars = sinceKnown * rate;
      for (const words of this.items) {
        const rest = words.text.length - words.placed;
        if (rest === 0) continue;
        reached.set(words, words.placed + Math.min(rest, Math.floor(chars)));
        ended.delete(words);
        chars -= rest;
        if (chars < 0) break;
      }
    }
    const spoken: Spoken[] = [];
    for (const words of this.items) {
      const at = reached.get(words);
      if (at === undefined) continue;
      const wordEnd = ended.has(words) ? 0 : words.text.slice(at).search(/\s/);
      spoken.push({ item_id: words.id, text: words.text.slice(0, wordEnd < 0 ? words.text.length : at + wordEnd) });
    }
    return spoken;
  }

  private wordsOf(item: string): Words {
    let words = this.items.find((other) => other.id === item);
    if (!words) {
      words = { id: item, text: "", placed: 0 };
      this.items.push(words);
    }
    return words;
  }
}
