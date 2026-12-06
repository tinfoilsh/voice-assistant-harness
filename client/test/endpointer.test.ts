import { describe, expect, it } from "vitest";

import { Endpointer } from "../src/endpointer.js";

/** Runs a pattern of speech (`s`) and silence (`.`), one character per 32 ms window. */
function run(pattern: string): [string, number][] {
  const endpointer = new Endpointer();
  const events: [string, number][] = [];
  [...pattern].forEach((char, index) => {
    for (const event of endpointer.feed(char === "s" ? 0.9 : 0.05)) {
      events.push([event.kind === "segment_end" && !event.confirmed ? "segment_dropped" : event.kind, index]);
    }
  });
  return events;
}

describe("Endpointer", () => {
  it("closes the segment after 320 ms of silence and the turn after 640 ms", () => {
    expect(run("..ssssssssss" + ".".repeat(25))).toEqual([
      ["segment_start", 2],
      ["speech_confirmed", 6],
      ["segment_end", 21],
      ["turn_end", 31],
    ]);
  });

  it("continues the turn when speech resumes after a short pause", () => {
    const kinds = run("ssssssss" + ".".repeat(14) + "ssssssss" + ".".repeat(25)).map(([kind]) => kind);
    expect(kinds).toEqual(["segment_start", "speech_confirmed", "segment_end", "segment_start", "speech_confirmed", "segment_end", "turn_end"]);
  });

  it("drops a sound too short to be speech", () => {
    expect(run("..ss" + ".".repeat(30))).toEqual([
      ["segment_start", 2],
      ["segment_dropped", 13],
    ]);
  });

  it("ends the turn at the real speech when a short sound follows it", () => {
    const events = run("ssssssss" + ".".repeat(12) + "s" + ".".repeat(30));
    expect(events.map(([kind]) => kind)).toEqual(["segment_start", "speech_confirmed", "segment_end", "segment_start", "segment_dropped", "turn_end"]);
    // The short sound holds the turn open only until its own segment closes.
    expect(events.at(-1)).toEqual(["turn_end", 30]);
  });

  it("holds the turn open for speech that starts just before the deadline", () => {
    const events = run("ssssssss" + ".".repeat(19) + "ssssssss" + ".".repeat(25));
    expect(events.filter(([kind]) => kind === "turn_end")).toEqual([["turn_end", 54]]);
  });

  it("reports the speech heard in the segment under way", () => {
    const endpointer = new Endpointer();
    for (let window = 0; window < 9; window++) endpointer.feed(0.9);
    expect(endpointer.voicedMs).toBe(288);
    expect(endpointer.inSegment && endpointer.confirmed).toBe(true);
  });
});
