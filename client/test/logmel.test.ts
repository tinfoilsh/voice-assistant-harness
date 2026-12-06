import { readFileSync } from "node:fs";

import { describe, expect, it } from "vitest";

import { MEL_BANDS, MEL_FRAMES, whisperFeatures } from "../src/logmel.js";
import { INPUT_SAMPLE_RATE } from "../src/protocol.js";

/** Columns of the features that Whisper's own feature extractor computes for `signal`; `source` names it. */
const reference = JSON.parse(readFileSync(new URL("./logmel.reference.json", import.meta.url), "utf8")) as {
  frames: number[];
  short: number[][];
  long: number[][];
};

/** Three seconds of a rising tone in noise, half a second of them silent, made from whole numbers only. */
function signal(): Float32Array {
  let state = 1;
  return Float32Array.from({ length: 3 * INPUT_SAMPLE_RATE }, (_, index) => {
    state = (Math.imul(state, 1103515245) + 12345) & 0x7fffffff;
    const noise = ((state >> 16) % 2001) - 1000;
    const phase = (Math.floor((index * index) / 64) + 300 * index) % INPUT_SAMPLE_RATE;
    const tone = phase < INPUT_SAMPLE_RATE / 2 ? 6000 : -6000;
    const silent = index >= INPUT_SAMPLE_RATE && index < 1.5 * INPUT_SAMPLE_RATE;
    return silent ? 0 : (tone + noise) / 32768;
  });
}

/** The largest difference between the features and the reference columns. */
function difference(features: Float32Array, columns: number[][]): number {
  let largest = 0;
  reference.frames.forEach((frame, column) => {
    for (let band = 0; band < MEL_BANDS; band++) {
      largest = Math.max(largest, Math.abs(features[band * MEL_FRAMES + frame]! - columns[column]![band]!));
    }
  });
  return largest;
}

describe("whisperFeatures", () => {
  it("matches Whisper's feature extractor on audio shorter than 8 s, which gets silence in front", () => {
    const features = whisperFeatures(signal());
    expect(features.length).toBe(MEL_BANDS * MEL_FRAMES);
    expect(difference(features, reference.short)).toBeLessThan(1e-5);
  });

  it("matches it on the last 8 s of longer audio", () => {
    const once = signal();
    const thrice = new Float32Array(3 * once.length);
    for (let copy = 0; copy < 3; copy++) thrice.set(once, copy * once.length);
    expect(difference(whisperFeatures(thrice), reference.long)).toBeLessThan(1e-5);
  });

  it("gives silence the lowest value everywhere", () => {
    const features = whisperFeatures(new Float32Array(INPUT_SAMPLE_RATE));
    expect([...new Set(features)]).toEqual([-1.5]);
  });
});
