import { describe, expect, it } from "vitest";

import { VoiceAssistant } from "../src/assistant.js";
import { CREATED, Enclave, settle } from "./enclave.js";

describe("VoiceAssistant", () => {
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
