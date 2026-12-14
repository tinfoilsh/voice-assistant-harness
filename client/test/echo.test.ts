import { describe, expect, it } from "vitest";

import { ECHO_BLOCK, ECHO_CANCELLER, type EchoReadings } from "../src/echo.js";
import { MOVED, NEAR_WALL, RATE, at, decibels, echo, hiss, likeness, mix, power, voice } from "./signals.js";

interface Canceller {
  learned: boolean;
  process(microphone: Float32Array, far: Float32Array, out: Float32Array): void;
  readings(): EchoReadings;
}

/** The class as the capture worklet gets it: built from the same source text. */
const EchoCanceller = new Function(`${ECHO_CANCELLER}; return EchoCanceller;`)() as new () => Canceller;

/** Runs the canceller and brings its output, one block late, back in step with its input. */
function cancel(microphone: Float32Array, far: Float32Array, canceller = new EchoCanceller()): Float32Array {
  const out = new Float32Array(microphone.length);
  const block = new Float32Array(ECHO_BLOCK);
  for (let from = 0; from + ECHO_BLOCK <= microphone.length; from += ECHO_BLOCK) {
    canceller.process(microphone.subarray(from, from + ECHO_BLOCK), far.subarray(from, from + ECHO_BLOCK), block);
    if (from >= ECHO_BLOCK) out.set(block, from - ECHO_BLOCK);
  }
  return out;
}

const SECONDS = 10;
const assistant = voice(SECONDS, 120, 1);
const room = hiss(SECONDS * RATE, 0.001, 9);

describe("a microphone that hears nothing of the assistant", () => {
  it("passes unchanged while nothing plays", () => {
    const talker = voice(3, 210, 2);
    const out = cancel(talker, new Float32Array(talker.length));
    for (let i = 0; i < talker.length - 2 * ECHO_BLOCK; i++) expect(Math.abs(out[i]! - talker[i]!)).toBeLessThan(1e-4);
  });

  it("opens for a talker once the assistant spoke for a while without an echo", () => {
    const talker = at(voice(2, 210, 2), 5, SECONDS);
    const out = cancel(mix(talker, room), assistant);
    expect(likeness(out, talker, 5, 7)).toBeGreaterThan(0.98);
  });

  it("opens for a talker who also spoke while the assistant said its first words", () => {
    const talker = mix(at(voice(1, 210, 2), 0.5, SECONDS), at(voice(2, 210, 3), 6, SECONDS));
    const out = cancel(mix(talker, room), assistant);
    expect(likeness(out, talker, 6, 8)).toBeGreaterThan(0.98);
  });
});

describe("a microphone that hears the assistant", () => {
  it("is silent once the way from the loudspeaker is learned", () => {
    const heard = mix(echo(assistant, NEAR_WALL), room);
    const canceller = new EchoCanceller();
    const out = cancel(heard.subarray(0, 2 * RATE), assistant.subarray(0, 2 * RATE), canceller);
    expect(canceller.learned).toBe(true);
    expect(decibels(power(out, 0, 2) / power(heard, 0, 2))).toBeLessThan(-40);
    const all = cancel(heard, assistant);
    expect(decibels(power(all, 2, SECONDS) / power(heard, 2, SECONDS))).toBeLessThan(-40);
  });

  it("is silent with a loudspeaker that distorts", () => {
    const driven = assistant.map((sample) => Math.tanh(3 * sample) / 3 + 0.3 * sample * Math.abs(sample));
    const heard = mix(echo(driven, NEAR_WALL), room);
    const out = cancel(heard, assistant);
    expect(decibels(power(out, 2, SECONDS) / power(heard, 2, SECONDS))).toBeLessThan(-40);
  });

  it("tells where the echo lies and how much of it the filter removes", () => {
    const canceller = new EchoCanceller();
    cancel(mix(echo(assistant, NEAR_WALL), room), assistant, canceller);
    const readings = canceller.readings();
    expect(readings.learned).toBe(true);
    expect(readings.learnedAfterMs).toBeLessThan(1500);
    // The strongest path of NEAR_WALL is 640 samples long.
    expect(readings.delayMs).toBe(40);
    expect(readings.removedDb).toBeGreaterThan(10);
    expect(readings.opened).toBe(0);
  });

  it("lets a talker through, and is silent again after", () => {
    const heard = echo(assistant, NEAR_WALL);
    // Half as loud as the echo.
    const talker = at(voice(2, 210, 2), 5, SECONDS, 0.5 * Math.sqrt(power(heard) / 0.05 ** 2));
    const canceller = new EchoCanceller();
    const out = cancel(mix(heard, talker, room), assistant, canceller);
    expect(canceller.readings().opened).toBeGreaterThan(0);
    expect(likeness(out, talker, 5.1, 7)).toBeGreaterThan(0.9);
    expect(Math.abs(decibels(power(out, 5.1, 7) / power(talker, 5.1, 7)))).toBeLessThan(2);
    expect(decibels(power(out, 2, 5) / power(heard, 2, 5))).toBeLessThan(-40);
    expect(decibels(power(out, 7.5, SECONDS) / power(heard, 7.5, SECONDS))).toBeLessThan(-40);
  });

  it("stays silent while the assistant speaks when the echo arrives too late to be learned", () => {
    // 275 ms: past the 256 ms the filter spans.
    const heard = mix(echo(assistant, [[4400, 0.6]]), room);
    const canceller = new EchoCanceller();
    const out = cancel(heard, assistant, canceller);
    expect(canceller.learned).toBe(false);
    expect(decibels(power(out, 1, SECONDS) / power(heard, 1, SECONDS))).toBeLessThan(-30);
  });

  it("finds the way again when it changes", () => {
    const moved = 4 * RATE;
    const heard = mix(echo(assistant, NEAR_WALL, 0, moved), echo(assistant, MOVED, moved), room);
    const out = cancel(heard, assistant);
    expect(decibels(power(out, 6, SECONDS) / power(heard, 6, SECONDS))).toBeLessThan(-40);
  });
});
