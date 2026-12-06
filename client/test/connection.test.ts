import { describe, expect, it } from "vitest";

import { VoiceConnection } from "../src/connection.js";
import type { ServerEvent } from "../src/protocol.js";

interface Sent {
  path: string;
  authorization: string | null;
  body: { session?: unknown; seq?: number; events?: { type: string }[] };
}

/** Stands in for the harness: one event stream and a script of answers to event requests. */
class Harness {
  sent: Sent[] = [];
  answers: (() => Response | Promise<Response>)[] = [];
  private stream!: ReadableStreamDefaultController<Uint8Array>;
  readonly body = new ReadableStream<Uint8Array>({ start: (controller) => void (this.stream = controller) });

  fetch: typeof fetch = async (input, init) => {
    const path = new URL(String(input)).pathname;
    const headers = new Headers(init?.headers);
    this.sent.push({ path, authorization: headers.get("Authorization"), body: JSON.parse(String(init?.body)) });
    if (path === "/v1/voice/sessions") return new Response(this.body, { headers: { "Content-Type": "text/event-stream" } });
    const answer = this.answers.shift();
    return answer ? answer() : new Response(null, { status: 204 });
  };

  /** Writes text to the event stream, split wherever the test likes. */
  write(text: string): void {
    this.stream.enqueue(new TextEncoder().encode(text));
  }

  emit(event: object): void {
    this.write(`data: ${JSON.stringify(event)}\n\n`);
  }

  requests(): Sent[] {
    return this.sent.filter((sent) => sent.path === "/v1/voice/events");
  }
}

const READY = { type: "session.ready", session: "name-of-the-session", config: { speed: 1 } };

async function open(harness: Harness, token = "token-1") {
  const events: ServerEvent[] = [];
  const closed: (Error | undefined)[] = [];
  const connection = new VoiceConnection({
    baseURL: "https://voice.example",
    fetch: harness.fetch,
    credential: () => token,
    session: { speed: 1.2 },
    onEvent: (event) => events.push(event),
    onClose: (error) => closed.push(error),
  });
  harness.emit(READY);
  await connection.open();
  return { connection, events, closed };
}

const settle = () => new Promise((resolve) => setTimeout(resolve, 20));

describe("VoiceConnection", () => {
  it("opens a session with the caller's settings and credential", async () => {
    const harness = new Harness();
    const { events } = await open(harness);
    expect(harness.sent[0]).toEqual({ path: "/v1/voice/sessions", authorization: "Bearer token-1", body: { session: { speed: 1.2 } } });
    expect(events.map((event) => event.type)).toEqual(["session.ready"]);
  });

  it("reads events that arrive split across chunks, and skips keep-alives", async () => {
    const harness = new Harness();
    const { events } = await open(harness);
    harness.write(': keep-alive\n\ndata: {"type":"notice","mess');
    harness.write('age":"héllo"}\n\ndata: {"type":"turn.dropped","turn":1,"reason":"x"}\n\n');
    await settle();
    expect(events.slice(1)).toEqual([
      { type: "notice", message: "héllo" },
      { type: "turn.dropped", turn: 1, reason: "x" },
    ]);
  });

  it("sends events in order, one numbered request at a time", async () => {
    const harness = new Harness();
    const { connection } = await open(harness);
    let release!: () => void;
    harness.answers.push(() => new Promise((resolve) => (release = () => resolve(new Response(null, { status: 204 })))));
    connection.send({ type: "audio", audio: "AAAA" });
    await settle();
    connection.send({ type: "audio", audio: "BBBB" });
    connection.send({ type: "turn.end" });
    await settle();
    expect(harness.requests()).toHaveLength(1);
    release();
    await settle();
    const requests = harness.requests();
    expect(requests.map((request) => request.body.seq)).toEqual([1, 2]);
    expect(requests[1]?.body.session).toBe("name-of-the-session");
    expect(requests[1]?.body.events?.map((event) => event.type)).toEqual(["audio", "turn.end"]);
  });

  it("sends a request again when the network failed, and accepts that the first one arrived", async () => {
    const harness = new Harness();
    const { connection, closed } = await open(harness);
    harness.answers.push(
      () => Promise.reject(new TypeError("network")),
      () => Response.json({ error: "seq is out of order", expected: 2 }, { status: 409 }),
    );
    connection.send({ type: "turn.end" });
    await new Promise((resolve) => setTimeout(resolve, 400));
    connection.send({ type: "text", text: "next" });
    await settle();
    expect(harness.requests().map((request) => request.body.seq)).toEqual([1, 1, 2]);
    expect(closed).toEqual([]);
  });

  it("ends when the harness no longer knows the session", async () => {
    const harness = new Harness();
    const { connection, closed } = await open(harness);
    harness.answers.push(() => Response.json({ error: "no such session" }, { status: 404 }));
    connection.send({ type: "turn.end" });
    await settle();
    expect(closed).toHaveLength(1);
    expect(closed[0]?.message).toContain("no such session");
    connection.send({ type: "turn.end" });
    await settle();
    expect(harness.requests()).toHaveLength(1);
  });

  it("ends with the reason the harness gives for closing the session", async () => {
    const harness = new Harness();
    const { closed } = await open(harness);
    harness.emit({ type: "error", scope: "session", message: "no request from the client in time" });
    await settle();
    expect(closed[0]?.message).toBe("no request from the client in time");
  });

  it("reports nothing when the page closes the session", async () => {
    const harness = new Harness();
    const { connection, closed } = await open(harness);
    connection.close();
    await settle();
    expect(closed).toEqual([undefined]);
  });
});
