import { expect, it } from "vitest";

import { decodePCM, encodePCM } from "../src/pcm.js";

it("round-trips samples through base64, little-endian", () => {
  const samples = Int16Array.from({ length: 70_000 }, (_, index) => (index * 7919) % 65536 - 32768);
  expect(decodePCM(encodePCM(samples))).toEqual(samples);
  expect(encodePCM(Int16Array.of(1, -2))).toBe("AQD+/w==");
});
