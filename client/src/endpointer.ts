import { INPUT_SAMPLE_RATE } from "./protocol.js";

/** Samples in one detection window, the size Silero v5 expects at 16 kHz. */
export const WINDOW_SAMPLES = 512;
export const WINDOW_MS = (WINDOW_SAMPLES * 1000) / INPUT_SAMPLE_RATE;

export interface EndpointerOptions {
  /** Speech probability that opens a segment. */
  startThreshold?: number;
  /** Speech probability below which a window inside a segment counts as silence. */
  stopThreshold?: number;
  /** Speech needed before a segment counts as someone talking. */
  minSpeechMs?: number;
  /** Silence that closes a segment, so its transcript is ready early. */
  segmentSilenceMs?: number;
  /** Silence that ends the turn. Speech that resumes sooner continues it. */
  endSilenceMs?: number;
}

export type EndpointEvent =
  | { kind: "segment_start" }
  | { kind: "speech_confirmed" }
  | { kind: "segment_end"; confirmed: boolean }
  | { kind: "turn_end" };

/**
 * Turns per-window speech probabilities into segments and turns. A turn is
 * one or more segments; an unconfirmed segment is a noise that was too short
 * to be speech.
 */
export class Endpointer {
  private readonly startThreshold: number;
  private readonly stopThreshold: number;
  private readonly minSpeechWindows: number;
  private readonly segmentSilenceWindows: number;
  private readonly endSilenceWindows: number;

  inSegment = false;
  confirmed = false;
  private voicedWindows = 0;
  private silenceWindows = 0;
  private turnOpen = false;
  /** Windows since the last voiced window of confirmed speech. */
  private sinceTurnSpeech = 0;

  constructor(options: EndpointerOptions = {}) {
    this.startThreshold = options.startThreshold ?? 0.5;
    this.stopThreshold = options.stopThreshold ?? 0.35;
    this.minSpeechWindows = Math.max(1, Math.round((options.minSpeechMs ?? 160) / WINDOW_MS));
    this.segmentSilenceWindows = Math.max(1, Math.round((options.segmentSilenceMs ?? 320) / WINDOW_MS));
    this.endSilenceWindows = Math.max(this.segmentSilenceWindows, Math.round((options.endSilenceMs ?? 640) / WINDOW_MS));
  }

  reset(): void {
    this.inSegment = false;
    this.confirmed = false;
    this.voicedWindows = 0;
    this.silenceWindows = 0;
    this.turnOpen = false;
    this.sinceTurnSpeech = 0;
  }

  /** Speech heard in the segment under way. */
  get voicedMs(): number {
    return this.inSegment ? this.voicedWindows * WINDOW_MS : 0;
  }

  feed(probability: number): EndpointEvent[] {
    const events: EndpointEvent[] = [];
    this.sinceTurnSpeech++;
    if (!this.inSegment) {
      if (probability >= this.startThreshold) {
        this.inSegment = true;
        this.confirmed = false;
        this.voicedWindows = 1;
        this.silenceWindows = 0;
        events.push({ kind: "segment_start" });
        this.confirm(events);
      }
    } else if (probability >= this.stopThreshold) {
      this.voicedWindows++;
      this.silenceWindows = 0;
      this.confirm(events);
    } else {
      this.silenceWindows++;
      if (this.silenceWindows >= this.segmentSilenceWindows) {
        this.inSegment = false;
        events.push({ kind: "segment_end", confirmed: this.confirmed });
      }
    }
    // A segment that is still open, even an unconfirmed one, holds the turn open.
    if (this.turnOpen && !this.inSegment && this.sinceTurnSpeech >= this.endSilenceWindows) {
      this.turnOpen = false;
      events.push({ kind: "turn_end" });
    }
    return events;
  }

  private confirm(events: EndpointEvent[]): void {
    if (!this.confirmed && this.voicedWindows >= this.minSpeechWindows) {
      this.confirmed = true;
      this.turnOpen = true;
      events.push({ kind: "speech_confirmed" });
    }
    if (this.confirmed) this.sinceTurnSpeech = 0;
  }
}
