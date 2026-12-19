import { afterEach, describe, expect, it, vi } from "vitest";

import { VoiceAssistant } from "../src/assistant.js";
import { stubAudio } from "./audio.js";
import { CREATED, Enclave, settle } from "./enclave.js";

afterEach(() => vi.unstubAllGlobals());

/** An assistant whose session the enclave opened, where the browser's audio is the test's. */
async function opened(enclave: Enclave, echoCancellation: "browser" | "own") {
  const creating = VoiceAssistant.create({
    url: "wss://voice.example/v1/voice/realtime",
    serverKey: enclave.key.publicKey,
    credential: () => "token-1",
    connect: enclave.connect,
    echoCancellation,
  });
  while (enclave.received.length === 0) await settle();
  enclave.emit(CREATED);
  return creating;
}

describe("VoiceAssistant", () => {
  it.each(["browser", "own"] as const)("gives back a microphone it is given after it was closed (echo cancellation: %s)", async (echoCancellation) => {
    const audio = stubAudio();
    const assistant = await opened(new Enclave(), echoCancellation);
    const starting = assistant.startMicrophone();
    while (audio.getUserMedia.mock.calls.length === 0) await settle();

    await assistant.close();
    const track = audio.grant();

    await expect(starting).rejects.toThrow("the session is over");
    expect(track.stop).toHaveBeenCalledOnce();
    expect(assistant.microphone).toBeUndefined();
    expect(audio.contexts.every((context) => context.closed)).toBe(true);
  });

  it("asks for no microphone once it was closed", async () => {
    const audio = stubAudio();
    const assistant = await opened(new Enclave(), "own");
    await assistant.close();

    await expect(assistant.startMicrophone()).rejects.toThrow("the session is over");

    expect(audio.getUserMedia).not.toHaveBeenCalled();
    expect(audio.contexts.every((context) => context.closed)).toBe(true);
  });

  it("ends the session when it cannot be created once the session is open", async () => {
    const enclave = new Enclave();
    const closed: (Error | undefined)[] = [];
    // Nothing plays audio where the tests run, so playback cannot be prepared.
    const creating = VoiceAssistant.create({
      url: "wss://voice.example/v1/voice/realtime",
      serverKey: enclave.key.publicKey,
      credential: () => "token-1",
      connect: enclave.connect,
      onEvent: () => {},
      onClose: (error) => closed.push(error),
    });
    while (enclave.received.length === 0) await settle();
    enclave.emit(CREATED);
    await expect(creating).rejects.toThrow();
    expect(enclave.left).toBe(true);
    expect(closed).toEqual([undefined]);
  });
});
