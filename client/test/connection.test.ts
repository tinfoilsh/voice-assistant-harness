import { generateKeypair, Handshake, type Transport } from "@tinfoilsh/noise";
import { describe, expect, it } from "vitest";

import { sessionKey, VoiceConnection, type Socket } from "../src/connection.js";
import type { ServerEvent, SessionUpdate } from "../src/protocol.js";

const PROTOCOL = "Noise_NK_25519_ChaChaPoly_BLAKE2s";
const PROLOGUE = new TextEncoder().encode("tinfoil realtime session v1");
const FRAME_BYTES = 65518;
const CREATED = { type: "session.created", session: { assistant_name: "Kevin" } };

type Received = { type: string; credential?: string; session?: unknown; audio?: string; item?: unknown };

/** Stands in for the enclave: the answering end of the channel over a socket in memory. */
class Enclave {
  readonly key = generateKeypair();
  readonly received: Received[] = [];
  /** Sealed messages as they crossed the network. */
  readonly wire: Uint8Array[] = [];
  protocol = "";
  private transport: Transport | undefined;
  private parts: Uint8Array[] = [];
  private client!: Socket;

  connect = (_url: string, protocol: string): Socket => {
    this.protocol = protocol;
    const socket: Socket = {
      binaryType: "",
      readyState: 1,
      bufferedAmount: 0,
      onopen: null,
      onmessage: null,
      onclose: null,
      send: (data) => queueMicrotask(() => this.take(data)),
      close: () => {
        (socket as { readyState: number }).readyState = 3;
      },
    };
    this.client = socket;
    queueMicrotask(() => socket.onopen?.({}));
    return socket;
  };

  private deliver(message: Uint8Array): void {
    this.client.onmessage?.({ data: message.buffer });
  }

  private take(message: Uint8Array): void {
    this.wire.push(message);
    if (!this.transport) {
      const handshake = Handshake.responder({ protocol: PROTOCOL, prologue: PROLOGUE, staticPrivateKey: this.key.privateKey });
      try {
        handshake.readMessage(message);
      } catch {
        this.close("the Noise handshake failed");
        return;
      }
      this.deliver(handshake.writeMessage());
      this.transport = handshake.intoTransport();
      return;
    }
    const frame = this.transport.readMessage(message);
    this.parts.push(frame.subarray(1));
    if (frame[0] !== 1) return;
    const text = this.parts.map((part) => new TextDecoder().decode(part)).join("");
    this.parts = [];
    this.received.push(JSON.parse(text) as Received);
  }

  /** Sends an event in pieces of at most `size` bytes. */
  emit(event: object, size = FRAME_BYTES): void {
    const data = new TextEncoder().encode(JSON.stringify(event));
    for (let at = 0; ; at += size) {
      const last = at + size >= data.length;
      const frame = new Uint8Array([last ? 1 : 0, ...data.subarray(at, at + size)]);
      this.deliver(this.transport!.writeMessage(frame));
      if (last) return;
    }
  }

  raw(message: Uint8Array): void {
    this.deliver(message);
  }

  close(reason: string): void {
    this.client.onclose?.({ reason });
  }
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 10));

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
    await expect(open(enclave, () => "token-1", generateKeypair().publicKey)).rejects.toThrow("the Noise handshake failed");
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
    third.close("");
    expect(dropped.closed.map((error) => error?.message)).toEqual(["the connection to the harness closed"]);
    dropped.connection.close();
    expect(dropped.closed).toHaveLength(1);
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
