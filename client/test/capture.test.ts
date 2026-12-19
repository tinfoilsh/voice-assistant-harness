import { afterEach, describe, expect, it, vi } from "vitest";

import { Capture } from "../src/capture.js";
import { stubAudio } from "./audio.js";

afterEach(() => vi.unstubAllGlobals());

describe("Capture", () => {
  it("keeps the microphone the browser gives it until it is closed", async () => {
    const audio = stubAudio();
    const capture = await Capture.create({ onFrame: () => {} });
    const starting = capture.startMicrophone();
    while (audio.getUserMedia.mock.calls.length === 0) await Promise.resolve();
    const track = audio.grant();
    await starting;
    expect(capture.microphone).toBe(track);
    expect(track.stop).not.toHaveBeenCalled();

    await capture.close();
    expect(track.stop).toHaveBeenCalledOnce();
  });

  it("gives back a microphone the browser gives it after it was closed", async () => {
    const audio = stubAudio();
    const capture = await Capture.create({ onFrame: () => {} });
    const starting = capture.startMicrophone();
    while (audio.getUserMedia.mock.calls.length === 0) await Promise.resolve();

    await capture.close();
    const track = audio.grant();
    await starting;

    expect(track.stop).toHaveBeenCalledOnce();
    expect(capture.microphone).toBeUndefined();
  });
});
