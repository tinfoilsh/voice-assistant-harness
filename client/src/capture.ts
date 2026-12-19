import type { EchoReadings } from "./echo.js";
import { INPUT_SAMPLE_RATE } from "./protocol.js";
import { CAPTURE_PROCESSOR, CAPTURE_WORKLET, addWorklet } from "./worklets.js";

export interface CaptureHandlers {
  /** One window of 512 samples at 16 kHz. */
  onFrame: (pcm: Int16Array) => void;
  /** Root mean square of the input, about ten times a second. */
  onLevel?: (rms: number) => void;
  /** The microphone stopped by itself, for example when it was unplugged. */
  onMicrophoneEnded?: () => void;
  /** What a capture that cancels echo itself tells of that work, about once a second. */
  onEcho?: (readings: EchoReadings) => void;
}

/**
 * What the page plays, for a capture that takes its echo out of the
 * microphone itself: the node that carries it, and the context that node and
 * the capture then share.
 */
export interface Played {
  context: AudioContext;
  node: AudioNode;
}

/** The microphone as it is, for a capture that cancels echo itself: the browser's processing would work against it. */
const UNPROCESSED: MediaTrackConstraints = { echoCancellation: false, noiseSuppression: false, autoGainControl: false };
const PROCESSED: MediaTrackConstraints = { echoCancellation: true, noiseSuppression: true, autoGainControl: true };

/** Turns a microphone, or any audio node, into 16 kHz mono PCM windows. */
export class Capture {
  readonly context: AudioContext;
  /** Connect a source here to capture it. */
  readonly input: AudioWorkletNode;
  private stream: MediaStream | undefined;
  private source: MediaStreamAudioSourceNode | undefined;
  private readonly handlers: CaptureHandlers;
  private readonly played: Played | undefined;
  private heard: AnalyserNode | undefined;
  private closed = false;

  private constructor(context: AudioContext, input: AudioWorkletNode, handlers: CaptureHandlers, played: Played | undefined) {
    this.context = context;
    this.input = input;
    this.handlers = handlers;
    this.played = played;
    input.port.onmessage = (event: MessageEvent) => {
      const data = event.data as { type: string; pcm: ArrayBuffer; rms: number; readings: EchoReadings };
      if (data.type === "frame") handlers.onFrame(new Int16Array(data.pcm));
      else if (data.type === "level") handlers.onLevel?.(data.rms);
      else if (data.type === "echo") handlers.onEcho?.(data.readings);
    };
  }

  /**
   * With `played`, the capture takes the echo of what the page plays out of
   * the microphone itself, and opens the microphone without the browser's
   * echo cancellation. `worklet` is where the page serves the capture
   * worklet, when it does.
   */
  static async create(handlers: CaptureHandlers, played?: Played, worklet?: string | URL): Promise<Capture> {
    const context = played?.context ?? new AudioContext({ latencyHint: "interactive" });
    await addWorklet(context, CAPTURE_WORKLET, worklet);
    const input = new AudioWorkletNode(context, CAPTURE_PROCESSOR, {
      numberOfInputs: played ? 2 : 1,
      numberOfOutputs: 1,
      outputChannelCount: [1],
      processorOptions: { cancelEcho: played !== undefined },
    });
    played?.node.connect(input, 0, 1);
    // A silent path to the destination keeps the node running in every browser.
    const sink = context.createGain();
    sink.gain.value = 0;
    input.connect(sink).connect(context.destination);
    return new Capture(context, input, handlers, played);
  }

  get microphone(): MediaStreamTrack | undefined {
    return this.stream?.getAudioTracks()[0];
  }

  /**
   * An analyser of what is captured, as it is sent: at 16 kHz, and after echo
   * cancellation when the capture does that itself.
   */
  get analyser(): AnalyserNode {
    if (!this.heard) {
      this.heard = this.context.createAnalyser();
      this.input.connect(this.heard);
    }
    return this.heard;
  }

  /** Starts or stops posting windows; `reset` restarts the resampler from silence. */
  enable(on: boolean, reset = false): void {
    this.input.port.postMessage({ type: "enable", on, reset });
  }

  /** Connects the microphone; windows are posted once capture is enabled. */
  async startMicrophone(constraints: MediaTrackConstraints = {}): Promise<void> {
    await this.context.resume();
    const stream = await navigator.mediaDevices.getUserMedia({
      video: false,
      audio: { ...(this.played ? UNPROCESSED : PROCESSED), channelCount: 1, ...constraints },
    });
    // Closed while the browser was asked for the microphone: nobody would stop it.
    if (this.closed) {
      for (const track of stream.getTracks()) track.stop();
      return;
    }
    this.stream = stream;
    this.source = this.context.createMediaStreamSource(stream);
    this.source.connect(this.input);
    const track = stream.getAudioTracks()[0];
    if (track) track.onended = () => this.handlers.onMicrophoneEnded?.();
  }

  stopMicrophone(): void {
    this.source?.disconnect();
    this.source = undefined;
    for (const track of this.stream?.getTracks() ?? []) {
      track.onended = null;
      track.stop();
    }
    this.stream = undefined;
  }

  async close(): Promise<void> {
    this.closed = true;
    this.stopMicrophone();
    this.enable(false);
    if (!this.played) return this.context.close();
    // The context is the player's to close.
    this.played.node.disconnect(this.input);
    this.input.disconnect();
  }
}

export { INPUT_SAMPLE_RATE };
