import { describe, expect, it } from "vitest";

import { Endpointer, type EndpointerOptions } from "../src/endpointer.js";

/**
 * Runs a pattern of speech (`s`) and silence (`.`), one character per 32 ms window.
 * `hold` answers each check, in order, with whether to hold the turn open.
 */
function run(pattern: string, options: EndpointerOptions = {}, hold: boolean[] = []): [string, number][] {
  const endpointer = new Endpointer(options);
  const events: [string, number][] = [];
  [...pattern].forEach((char, index) => {
    for (const event of endpointer.feed(char === "s" ? 0.9 : 0.05)) {
      events.push([event.kind === "segment_end" && !event.confirmed ? "segment_dropped" : event.kind, index]);
      if (event.kind === "turn_check" && hold.shift()) endpointer.hold();
    }
  });
  return events;
}

/** Asks 256 ms before the 640 ms of silence, as the assistant does for its end-of-turn model. */
const CHECKED = { checkLeadMs: 256 };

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

  it("asks whether to hold the turn before the silence ends it, and ends it on time without a hold", () => {
    expect(run("ssssssss" + ".".repeat(25), CHECKED)).toEqual([
      ["segment_start", 0],
      ["speech_confirmed", 4],
      ["segment_end", 17],
      ["turn_check", 19],
      ["turn_end", 27],
    ]);
  });

  it("keeps a held turn open until 1.5 s of silence, and still closes its segment after 320 ms", () => {
    expect(run("ssssssss" + ".".repeat(60), CHECKED, [true])).toEqual([
      ["segment_start", 0],
      ["speech_confirmed", 4],
      ["segment_end", 17],
      ["turn_check", 19],
      ["turn_held", 27],
      ["turn_end", 54],
    ]);
  });

  it("continues a held turn when speech resumes, and asks again at the next pause", () => {
    const events = run("ssssssss" + ".".repeat(34) + "ssssssss" + ".".repeat(60), CHECKED, [true, false]);
    expect(events.filter(([kind]) => kind.startsWith("turn_"))).toEqual([
      ["turn_check", 19],
      ["turn_held", 27],
      ["turn_check", 61],
      ["turn_end", 69],
    ]);
  });

  it("forgets a hold when speech resumes before the silence that ends a turn", () => {
    const events = run("ssssssss" + ".".repeat(15) + "ssssssss" + ".".repeat(60), CHECKED, [true, false]);
    expect(events.filter(([kind]) => kind.startsWith("turn_"))).toEqual([
      ["turn_check", 19],
      ["turn_check", 42],
      ["turn_end", 50],
    ]);
  });

  it("reports a hold where the turn would have ended, which is after a short sound in the silence", () => {
    const events = run("ssssssss" + ".".repeat(18) + "s" + ".".repeat(40), CHECKED, [true]);
    expect(events.slice(3)).toEqual([
      ["turn_check", 19],
      ["segment_start", 26],
      ["segment_dropped", 36],
      ["turn_held", 36],
      ["turn_end", 54],
    ]);
  });

  it("never asks without a lead, and ignores a hold when no turn is open", () => {
    const endpointer = new Endpointer();
    endpointer.hold();
    const kinds = ("ssssssss" + ".".repeat(25)).split("").flatMap((char) => endpointer.feed(char === "s" ? 0.9 : 0.05).map((event) => event.kind));
    expect(kinds).toEqual(["segment_start", "speech_confirmed", "segment_end", "turn_end"]);
  });

  it("reports the silence that ended the turn", () => {
    const silences = (hold: boolean) => {
      const endpointer = new Endpointer(CHECKED);
      return ("ssssssss" + ".".repeat(60)).split("").flatMap((char) =>
        endpointer.feed(char === "s" ? 0.9 : 0.05).flatMap((event) => {
          if (event.kind === "turn_check" && hold) endpointer.hold();
          return event.kind === "turn_end" ? [event.silenceMs] : [];
        }),
      );
    };
    expect(silences(false)).toEqual([640]);
    expect(silences(true)).toEqual([1504]);
  });

  it("reports the speech heard in the segment under way", () => {
    const endpointer = new Endpointer();
    for (let window = 0; window < 9; window++) endpointer.feed(0.9);
    expect(endpointer.voicedMs).toBe(288);
    expect(endpointer.inSegment && endpointer.confirmed).toBe(true);
  });
});
