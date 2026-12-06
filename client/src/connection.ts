import type { ClientEvent, Config, ConfigUpdate, ServerEvent } from "./protocol.js";

const SESSIONS_PATH = "/v1/voice/sessions";
const EVENTS_PATH = "/v1/voice/events";
/** A quiet client sends a request this often, well inside the harness's idle limit. */
const PING_MS = 30_000;
const SEND_ATTEMPTS = 3;
const RETRY_MS = 250;

export interface ConnectionOptions {
  /** Origin of the harness, or of a relay in front of it. */
  baseURL: string;
  /**
   * Sends the requests. Pass the Tinfoil SDK's verified `fetch` so that bodies
   * are sealed to the attested enclave; the default is the page's own fetch.
   */
  fetch?: typeof fetch;
  /**
   * The caller's Tinfoil API key or access token, read for every request so
   * that a refreshed token is picked up. Leave out when a relay adds it.
   */
  credential?: () => string | undefined | Promise<string | undefined>;
  session?: ConfigUpdate;
  onEvent: (event: ServerEvent) => void;
  /** Called once when the session ends; `error` is set unless the client closed it. */
  onClose: (error?: Error) => void;
}

/** One session with the harness: an event stream in, ordered requests out. */
export class VoiceConnection {
  private readonly options: ConnectionOptions;
  private readonly fetch: typeof fetch;
  private readonly abort = new AbortController();
  private name = "";
  private seq = 0;
  private outbox: ClientEvent[] = [];
  private sending = false;
  private closed = false;
  private lastSent = 0;
  private ping: ReturnType<typeof setInterval> | undefined;

  constructor(options: ConnectionOptions) {
    this.options = options;
    this.fetch = options.fetch ?? globalThis.fetch.bind(globalThis);
  }

  /** Opens the session and resolves with its settings once the harness is ready. */
  async open(): Promise<Config> {
    const response = await this.post(SESSIONS_PATH, { session: this.options.session ?? {} });
    if (!response.ok || !response.body) {
      throw new Error(`the harness refused the session: HTTP ${response.status} ${await describe(response)}`);
    }
    const events = readEvents(response.body);
    const first = await events.next();
    if (first.done || first.value.type !== "session.ready") {
      this.abort.abort();
      throw new Error("the harness did not start the session");
    }
    this.name = first.value.session;
    this.lastSent = Date.now();
    this.ping = setInterval(() => {
      if (Date.now() - this.lastSent >= PING_MS) void this.flush(true);
    }, PING_MS / 3);
    this.options.onEvent(first.value);
    void this.read(events);
    return first.value.config;
  }

  /** Queues events; they reach the harness in the order they were sent. */
  send(...events: ClientEvent[]): void {
    if (this.closed) return;
    this.outbox.push(...events);
    void this.flush(false);
  }

  close(): void {
    this.end();
  }

  private end(error?: Error): void {
    if (this.closed) return;
    this.closed = true;
    clearInterval(this.ping);
    this.abort.abort();
    this.options.onClose(error);
  }

  private async read(events: AsyncGenerator<ServerEvent>): Promise<void> {
    try {
      for await (const event of events) {
        if (this.closed) return;
        this.options.onEvent(event);
        if (event.type === "error" && event.scope === "session") {
          this.end(new Error(event.message));
          return;
        }
      }
      this.end(new Error("the event stream ended"));
    } catch (error) {
      this.end(error instanceof Error ? error : new Error(String(error)));
    }
  }

  private async flush(ping: boolean): Promise<void> {
    if (this.sending || this.closed || !this.name) return;
    this.sending = true;
    try {
      while (!this.closed && (this.outbox.length > 0 || ping)) {
        ping = false;
        const events = this.outbox;
        this.outbox = [];
        await this.deliver(this.seq + 1, events);
        this.seq++;
        this.lastSent = Date.now();
      }
    } catch (error) {
      this.end(error instanceof Error ? error : new Error(String(error)));
    } finally {
      this.sending = false;
    }
  }

  /** Sends one numbered request, again if the network failed before an answer. */
  private async deliver(seq: number, events: ClientEvent[]): Promise<void> {
    for (let attempt = 1; ; attempt++) {
      let response: Response;
      try {
        response = await this.post(EVENTS_PATH, { session: this.name, seq, events });
      } catch (error) {
        if (this.closed || attempt >= SEND_ATTEMPTS) throw error;
        await new Promise((resolve) => setTimeout(resolve, RETRY_MS * attempt));
        continue;
      }
      if (response.ok) return;
      if (response.status === 409) {
        // The harness applied an earlier attempt whose answer was lost.
        const refused = (await response.json().catch(() => ({}))) as { expected?: number };
        if (refused.expected === seq + 1) return;
      }
      throw new Error(`the harness refused the client's events: HTTP ${response.status} ${await describe(response)}`);
    }
  }

  private async post(path: string, body: unknown): Promise<Response> {
    const headers: Record<string, string> = { "Content-Type": "application/json" };
    const credential = await this.options.credential?.();
    if (credential) headers.Authorization = `Bearer ${credential}`;
    return this.fetch(new URL(path, this.options.baseURL).href, {
      method: "POST",
      headers,
      body: JSON.stringify(body),
      signal: this.abort.signal,
    });
  }
}

async function describe(response: Response): Promise<string> {
  if (response.bodyUsed) return "";
  const text = await response.text().catch(() => "");
  try {
    return String((JSON.parse(text) as { error?: unknown }).error ?? text);
  } catch {
    return text.slice(0, 300);
  }
}

/** Parses a `text/event-stream` body into the harness's events. */
export async function* readEvents(body: ReadableStream<Uint8Array>): AsyncGenerator<ServerEvent> {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let pending = "";
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) return;
      pending += decoder.decode(value, { stream: true });
      for (;;) {
        const end = pending.indexOf("\n\n");
        if (end < 0) break;
        const block = pending.slice(0, end);
        pending = pending.slice(end + 2);
        for (const line of block.split("\n")) {
          if (line.startsWith("data: ")) yield JSON.parse(line.slice(6)) as ServerEvent;
        }
      }
    }
  } finally {
    reader.cancel().catch(() => {});
  }
}
