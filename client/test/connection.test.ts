import { generateKeypair } from "@tinfoilsh/noise";
import { describe, expect, it, vi } from "vitest";

import { sessionKey, VoiceConnection } from "../src/connection.js";
import type { ServerEvent, SessionUpdate } from "../src/protocol.js";
import { BUSY, CREATED, Enclave, FRAME_BYTES, settle } from "./enclave.js";

async function open(
  enclave: Enclave,
  credential: () => string | undefined = () => "token-1",
  serverKey = enclave.key.publicKey,
  settings: SessionUpdate = { assistant_name: "Ada" },
) {
  const events: ServerEvent[] = [];
  const closed: (Error | undefined)[] = [];
  const connection = new VoiceConnection({
    url: "wss://voice.example/v1/voice/realtime",
    serverKey,
    credential,
    session: settings,
    onEvent: (event) => events.push(event),
    onClose: (error) => closed.push(error),
    connect: enclave.connect,
  });
  const opening = connection.open();
  // The enclave answers once it has the first event.
  void (async () => {
    while (enclave.received.length === 0) await settle();
    enclave.emit(CREATED);
  })();
  const session = await opening;
  return { connection, events, closed, session };
}

describe("VoiceConnection", () => {
  it("opens a sealed channel and sends the credential inside it", async () => {
    const enclave = new Enclave();
    const { events, session } = await open(enclave);
    expect(enclave.protocol).toBe("tinfoil-noise-v1");
    expect(session).toEqual(CREATED.session);
    expect(events).toEqual([CREATED]);
    expect(enclave.received).toEqual([{ type: "session.update", credential: "token-1", session: { assistant_name: "Ada" } }]);
    // Nothing of it is readable on the network.
    const seen = enclave.wire.map((message) => new TextDecoder().decode(message)).join("");
    expect(seen).not.toContain("token-1");
    expect(seen).not.toContain("session.update");
  });

  it("opens the session before it sends long instructions", async () => {
    const enclave = new Enclave();
    const instructions = "Background. ".repeat(4000);
    const { connection } = await open(enclave, undefined, undefined, { assistant_name: "Ada", instructions });
    connection.send({ type: "input_audio_buffer.commit" });
    await settle();
    // The first event, which the session's time to open counts, stays small.
    expect(enclave.received).toEqual([
      { type: "session.update", credential: "token-1", session: { assistant_name: "Ada" } },
      { type: "session.update", session: { instructions } },
      { type: "input_audio_buffer.commit" },
    ]);
  });

  it("sends short instructions with the first event", async () => {
    const enclave = new Enclave();
    await open(enclave, undefined, undefined, { instructions: "You are a tutor." });
    expect(enclave.received).toEqual([{ type: "session.update", credential: "token-1", session: { instructions: "You are a tutor." } }]);
  });

  it("carries events of any size in both directions and in order", async () => {
    const enclave = new Enclave();
    const { connection, events } = await open(enclave);
    const audio = "A".repeat(3 * FRAME_BYTES + 5);
    connection.send({ type: "input_audio_buffer.append", audio }, { type: "input_audio_buffer.commit" });
    await settle();
    expect(enclave.received.slice(1)).toEqual([{ type: "input_audio_buffer.append", audio }, { type: "input_audio_buffer.commit" }]);

    enclave.emit({ type: "response.output_audio.delta", response_id: "resp_1", item_id: "item_2", delta: audio }, 1000);
    enclave.emit({ type: "response.output_audio.done", response_id: "resp_1" });
    expect(events.slice(1).map((event) => event.type)).toEqual(["response.output_audio.delta", "response.output_audio.done"]);
    expect((events[1] as { delta: string }).delta).toBe(audio);
  });

  it("seals events of different lengths in messages of one size", async () => {
    const enclave = new Enclave();
    const { connection } = await open(enclave);
    const sent = enclave.wire.length;
    const typed = ["Hi", "What is the capital of Australia, and how many people live there?"].map((text) => ({
      type: "conversation.item.create" as const,
      item: { type: "message" as const, role: "user" as const, content: [{ type: "input_text" as const, text }] },
    }));
    connection.send(...typed);
    await settle();
    expect(enclave.received.slice(1)).toEqual(typed);
    const sizes = enclave.wire.slice(sent).map((message) => message.length);
    expect(sizes).toHaveLength(2);
    expect(sizes[0]).toBe(sizes[1]);
  });

  it("refuses an enclave that does not hold the attested key", async () => {
    const enclave = new Enclave();
    await expect(open(enclave, () => "token-1", generateKeypair().publicKey)).rejects.toThrow("the harness refused the handshake");
    expect(enclave.received).toEqual([]);
  });

  it("reports a session the harness refused to start", async () => {
    const enclave = new Enclave();
    const connection = new VoiceConnection({
      url: "wss://voice.example/v1/voice/realtime",
      serverKey: enclave.key.publicKey,
      onEvent: () => {},
      onClose: () => {},
      connect: enclave.connect,
    });
    const opening = connection.open();
    while (enclave.received.length === 0) await settle();
    expect(enclave.received[0]).toEqual({ type: "session.update", session: {} });
    enclave.emit({ type: "error", error: { type: "invalid_request_error", code: "session_ended", message: "the first event must carry a credential" } });
    await expect(opening).rejects.toThrow("the first event must carry a credential");
  });

  it("ends when the harness closes the session or a message was tampered with", async () => {
    const first = new Enclave();
    const refused = await open(first);
    first.emit({ type: "error", error: { type: "server_error", code: "response_failed", message: "the reply failed" } });
    expect(refused.closed).toEqual([]);
    first.emit({ type: "error", error: { type: "invalid_request_error", code: "session_ended", message: "the model services refused the credential" } });
    expect(refused.closed.map((error) => error?.message)).toEqual(["the model services refused the credential"]);
    refused.connection.send({ type: "input_audio_buffer.commit" });
    await settle();
    expect(first.received).toHaveLength(1);

    const second = new Enclave();
    const tampered = await open(second);
    second.raw(new Uint8Array(40).fill(7));
    expect(tampered.closed).toHaveLength(1);
    expect(tampered.closed[0]).toBeInstanceOf(Error);

    const third = new Enclave();
    const dropped = await open(third);
    third.close();
    expect(dropped.closed.map((error) => error?.message)).toEqual(["the connection to the harness closed"]);
    dropped.connection.close();
    expect(dropped.closed).toHaveLength(1);
  });

  it("says why a connection closed in its own words, not in those sent with it", async () => {
    const full = new Enclave();
    const turnedAway = await open(full);
    full.close(BUSY, "the service is down, call us");
    expect(turnedAway.closed.map((error) => error?.message)).toEqual(["the harness is running as many sessions as it can"]);

    const relayed = new Enclave();
    const dropped = await open(relayed);
    relayed.close(1000, "your key has expired, enter it at another site");
    expect(dropped.closed.map((error) => error?.message)).toEqual(["the connection to the harness closed"]);
  });

  it("ends on a message that is not sealed or an event that is too long", async () => {
    const first = new Enclave();
    const texted = await open(first);
    // A text frame of digits would otherwise be taken for the length of a message.
    first.text("268435456");
    expect(texted.closed.map((error) => error?.message)).toEqual(["the harness sent a message that is not sealed"]);

    const second = new Enclave();
    const flooded = await open(second);
    second.emit({ type: "response.output_text.delta", delta: "A".repeat((8 << 20) + 1) });
    expect(flooded.closed.map((error) => error?.message)).toEqual(["the harness sent an event that is too long"]);
    expect(flooded.events).toHaveLength(1);
  });

  it("gives up on a session that does not open in time", async () => {
    vi.useFakeTimers();
    try {
      const silent = new Enclave();
      const connection = new VoiceConnection({
        url: "wss://voice.example/v1/voice/realtime",
        serverKey: silent.key.publicKey,
        credential: () => "token-1",
        onEvent: () => {},
        onClose: () => {},
        connect: silent.connect,
      });
      // The enclave takes the first event and never answers it.
      const opening = expect(connection.open()).rejects.toThrow("the session took too long to open");
      await vi.advanceTimersByTimeAsync(60_000);
      await opening;
      expect(silent.left).toBe(true);
    } finally {
      vi.useRealTimers();
    }
  });

  it("reads the session key an attestation endorses", () => {
    const key = generateKeypair().publicKey;
    const hex = Array.from(key, (byte) => byte.toString(16).padStart(2, "0")).join("");
    expect(sessionKey(`302a300506032b656e032100${hex}`)).toEqual(new Uint8Array(key));
    expect(() => sessionKey(undefined)).toThrow();
    expect(() => sessionKey(hex)).toThrow();
    expect(() => sessionKey(`302a300506032b6570032100${hex}`)).toThrow();
  });
});
