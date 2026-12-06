import { Capture } from "./capture.js";
import { VoiceConnection, type ConnectionOptions } from "./connection.js";
import { Endpointer, WINDOW_MS, type EndpointEvent, type EndpointerOptions } from "./endpointer.js";
import { decodePCM, encodePCM } from "./pcm.js";
import { Player } from "./player.js";
import type { ClientEvent, Config, ConfigUpdate, Message, ServerEvent } from "./protocol.js";
import { SpeechDetector, type DetectorOptions } from "./vad.js";

/** Audio kept from before a segment opened, so that its first sounds are not lost. */
const PREROLL_MS = 320;
/** Speech needed to interrupt a reply that is audible; echoes are often shorter. */
const BARGE_IN_SPEECH_MS = 280;

/** A function the model may call; it runs in the page. */
export interface Tool {
  /** The function's definition in the chat completions format. */
  definition: { type: "function"; function: { name: string; description?: string; parameters?: unknown } };
  /** Returns what the model reads as the result. */
  run: (args: Record<string, unknown>) => unknown | Promise<unknown>;
}

/** What the assistant is doing, for a page to show. */
export type Activity = "idle" | "listening" | "hearing" | "thinking" | "speaking";

export interface AssistantOptions extends Pick<ConnectionOptions, "url" | "serverKey" | "credential" | "connect"> {
  /** Settings the session opens with; `messages` restores an earlier conversation. */
  session?: ConfigUpdate;
  tools?: Tool[];
  /** Where the page serves the speech detector's model and runtime. */
  detector: DetectorOptions;
  endpointing?: EndpointerOptions;
  /**
   * Whether speaking over a reply interrupts it. With "off" the microphone is
   * ignored while a reply is audible, for speakers without echo cancellation.
   */
  bargeIn?: "speech" | "off";
  /** Audio buffered before a reply starts playing. */
  prebufferMs?: number;
  /** Every event of the session, as the harness sent it. */
  onEvent?: (event: ServerEvent) => void;
  onActivity?: (activity: Activity) => void;
  /** Each decision of turn detection, as it is made. */
  onEndpoint?: (event: EndpointEvent) => void;
  /** The session ended; `error` is set unless the page closed it. */
  onClose?: (error?: Error) => void;
  onLevel?: (rms: number) => void;
  onMicrophoneEnded?: () => void;
}

interface Reply {
  id: string;
  /** The player's number for the reply, once the page may play audio. */
  playing: number | undefined;
  audible: boolean;
  /** Playback was stopped here; audio that still arrives is dropped. */
  stopped: boolean;
  done: boolean;
}

/** A spoken conversation with the harness from a web page. */
export class VoiceAssistant {
  /** The conversation as the caller heard it, to restore it in a later session. */
  history: Message[] = [];
  config!: Config;

  private readonly options: AssistantOptions;
  private readonly connection: VoiceConnection;
  private readonly tools: Map<string, Tool>;
  private readonly endpointer: Endpointer;
  private bargeIn: "speech" | "off";
  private capture: Capture | undefined;
  private detector: SpeechDetector | undefined;
  private player: Player | undefined;
  private reply: Reply | undefined;
  private activity: Activity = "idle";
  private listening = false;
  private segmentOpen = false;
  private preroll: Int16Array[] = [];
  /** Windows wait here so that they are scored in order. */
  private scoring: Promise<void> = Promise.resolve();

  private constructor(options: AssistantOptions) {
    this.options = options;
    this.bargeIn = options.bargeIn ?? "speech";
    this.tools = new Map((options.tools ?? []).map((tool) => [tool.definition.function.name, tool]));
    this.endpointer = new Endpointer(options.endpointing);
    const session: ConfigUpdate = { ...options.session };
    if (options.tools?.length) session.tools = options.tools.map((tool) => tool.definition);
    this.connection = new VoiceConnection({
      url: options.url,
      serverKey: options.serverKey,
      credential: options.credential,
      connect: options.connect,
      session,
      onEvent: (event) => this.onEvent(event),
      onClose: (error) => {
        void this.release();
        options.onClose?.(error);
      },
    });
  }

  /** Opens a session. Call from a click, so that the browser lets the page play audio. */
  static async create(options: AssistantOptions): Promise<VoiceAssistant> {
    const assistant = new VoiceAssistant(options);
    assistant.config = await assistant.connection.open();
    await assistant.unlockAudio();
    return assistant;
  }

  /**
   * Prepares playback and asks the browser to start it. A browser grants that
   * only once the page was clicked, so call this again from a click; a reply
   * that arrives before is not played.
   */
  async unlockAudio(): Promise<void> {
    this.player ??= await Player.create(
      {
        onStarted: (reply, played) => this.onPlayback(reply, played, { started: true }),
        onProgress: (reply, played) => this.onPlayback(reply, played, {}),
        onDrained: (reply, played) => this.onPlayback(reply, played, { drained: true }),
      },
      this.options.prebufferMs,
    );
    // Not awaited: the browser leaves the request pending until the page was clicked.
    void this.player.context.resume().catch(() => {});
  }

  get microphone(): MediaStreamTrack | undefined {
    return this.capture?.microphone;
  }

  /** The node that captured audio enters; connect another source to replay a recording. */
  async captureInput(): Promise<AudioWorkletNode> {
    return (await this.prepareCapture()).input;
  }

  async startMicrophone(constraints?: MediaTrackConstraints): Promise<void> {
    const capture = await this.prepareCapture();
    await capture.startMicrophone(constraints);
    this.listen(true);
  }

  stopMicrophone(): void {
    this.capture?.stopMicrophone();
    this.listen(false);
  }

  /** Starts or stops turning captured audio into turns. */
  listen(on: boolean): void {
    if (on === this.listening) return;
    this.listening = on;
    this.capture?.enable(on, on);
    if (!on) this.dropSegment();
    this.rest();
  }

  /** Sends a typed turn. */
  sendText(text: string): void {
    this.connection.send({ type: "text", text });
  }

  /** Changes settings; a reply under way keeps the ones it started with. */
  update(settings: ConfigUpdate): void {
    this.connection.send({ type: "session.update", session: settings });
  }

  setBargeIn(mode: "speech" | "off"): void {
    this.bargeIn = mode;
  }

  /** Stops the reply under way. */
  async stop(): Promise<void> {
    await this.interrupt("stop");
  }

  async close(): Promise<void> {
    this.connection.close();
    await this.release();
  }

  private async release(): Promise<void> {
    this.listening = false;
    const { capture, player, detector } = this;
    this.capture = this.player = this.detector = undefined;
    await Promise.allSettled([capture?.close(), player?.close(), detector?.close()]);
  }

  private async prepareCapture(): Promise<Capture> {
    this.detector ??= await SpeechDetector.create(this.options.detector);
    this.capture ??= await Capture.create({
      onFrame: (pcm) => {
        this.scoring = this.scoring.then(() => this.onWindow(pcm)).catch(() => {});
      },
      onLevel: this.options.onLevel,
      onMicrophoneEnded: () => {
        this.stopMicrophone();
        this.options.onMicrophoneEnded?.();
      },
    });
    await this.capture.context.resume();
    return this.capture;
  }

  private setActivity(activity: Activity): void {
    if (activity === this.activity) return;
    this.activity = activity;
    this.options.onActivity?.(activity);
  }

  /** Shows what the assistant does when no reply is under way. */
  private rest(): void {
    if (this.reply && !this.reply.done) return;
    if (this.listening && this.endpointer.inSegment && this.endpointer.confirmed) this.setActivity("hearing");
    else this.setActivity(this.listening ? "listening" : "idle");
  }

  private async onWindow(pcm: Int16Array): Promise<void> {
    const detector = this.detector;
    if (!detector || !this.listening) return;
    if (this.bargeIn === "off" && this.reply?.audible) {
      // Half-duplex: the microphone is ignored while the assistant is audible.
      this.dropSegment();
      this.remember(pcm);
      return;
    }
    const events = this.endpointer.feed(await detector.probability(pcm));
    if (!this.listening) return;
    const outgoing: ClientEvent[] = [];
    if (events.some((event) => event.kind === "segment_start")) {
      this.segmentOpen = true;
      for (const earlier of this.preroll) outgoing.push({ type: "audio", audio: encodePCM(earlier) });
    }
    if (this.segmentOpen) outgoing.push({ type: "audio", audio: encodePCM(pcm) });
    this.remember(pcm);
    for (const event of events) {
      this.options.onEndpoint?.(event);
      if (event.kind === "speech_confirmed") {
        if (!this.reply || this.reply.done) this.setActivity("hearing");
      } else if (event.kind === "segment_end") {
        this.segmentOpen = false;
        outgoing.push({ type: "segment.end", discard: !event.confirmed });
        if (!event.confirmed) this.rest();
      } else if (event.kind === "turn_end") {
        outgoing.push({ type: "turn.end" });
      }
    }
    if (outgoing.length) this.connection.send(...outgoing);
    const reply = this.reply;
    if (reply && !reply.done && !reply.stopped && this.endpointer.inSegment && this.endpointer.confirmed) {
      const needed = reply.audible ? BARGE_IN_SPEECH_MS : 0;
      if (this.endpointer.voicedMs >= needed) void this.interrupt("barge_in");
    }
  }

  private remember(pcm: Int16Array): void {
    this.preroll.push(pcm);
    if (this.preroll.length > Math.round(PREROLL_MS / WINDOW_MS)) this.preroll.shift();
  }

  /** Abandons the segment under way, as a sound that was not speech. */
  private dropSegment(): void {
    if (this.segmentOpen) {
      this.segmentOpen = false;
      this.connection.send({ type: "segment.end", discard: true });
    }
    this.endpointer.reset();
    this.detector?.reset();
  }

  private async interrupt(reason: "stop" | "barge_in"): Promise<void> {
    const reply = this.reply;
    if (!reply || reply.done || reply.stopped) return;
    const played = await this.silence(reply);
    this.connection.send({ type: "response.cancel", response: reply.id, played_samples: played, reason });
  }

  /** Stops a reply's playback at once and returns the samples that were played. */
  private async silence(reply: Reply): Promise<number> {
    reply.stopped = true;
    reply.audible = false;
    if (reply.playing === undefined || !this.player) return 0;
    return this.player.flush(reply.playing);
  }

  private onPlayback(playing: number, played: number, state: { started?: boolean; drained?: boolean }): void {
    const reply = this.reply;
    if (!reply || reply.playing !== playing || reply.stopped) return;
    if (state.started) {
      reply.audible = true;
      this.setActivity("speaking");
    }
    if (state.drained) reply.audible = false;
    this.connection.send({ type: "playback", response: reply.id, played_samples: played, ...state });
  }

  private onEvent(event: ServerEvent): void {
    switch (event.type) {
      case "session.updated":
        this.config = event.config;
        break;
      case "response.start": {
        const previous = this.reply;
        if (previous && !previous.done) void this.silence(previous);
        this.reply = { id: event.response, playing: this.player?.running ? this.player.begin() : undefined, audible: false, stopped: false, done: false };
        this.setActivity("thinking");
        break;
      }
      case "audio": {
        const reply = this.current(event.response);
        if (reply?.playing !== undefined) this.player?.push(reply.playing, decodePCM(event.audio));
        break;
      }
      case "audio.end": {
        const reply = this.current(event.response);
        if (reply?.playing !== undefined) this.player?.end(reply.playing);
        break;
      }
      case "playback.stop": {
        const reply = this.reply?.id === event.response ? this.reply : undefined;
        const answer = (played: number) =>
          this.connection.send({ type: "playback", response: event.response, played_samples: played, stopped: true });
        if (reply && !reply.stopped) void this.silence(reply).then(answer);
        else answer(0);
        break;
      }
      case "tool.call":
        void this.runTool(event.call.id, event.call.function.name, event.call.function.arguments);
        break;
      case "response.done":
        if (this.reply?.id === event.response) {
          this.reply.done = true;
          this.reply.audible = false;
          this.rest();
        }
        break;
      case "history":
        this.history = event.messages ?? [];
        break;
      case "turn.dropped":
      case "turn.passed":
      case "error":
        this.rest();
        break;
    }
    this.options.onEvent?.(event);
  }

  /** The reply under way, if `id` names it and its playback was not stopped. */
  private current(id: string): Reply | undefined {
    return this.reply?.id === id && !this.reply.stopped ? this.reply : undefined;
  }

  private async runTool(call: string, name: string, args: string): Promise<void> {
    let output: unknown;
    try {
      const tool = this.tools.get(name);
      if (!tool) throw new Error(`no tool named ${name}`);
      output = await tool.run(JSON.parse(args || "{}") as Record<string, unknown>);
    } catch (error) {
      output = { error: error instanceof Error ? error.message : String(error) };
    }
    this.connection.send({ type: "tool.result", call, output: typeof output === "string" ? output : JSON.stringify(output ?? null) });
  }
}
