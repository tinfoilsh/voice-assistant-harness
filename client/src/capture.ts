import { INPUT_SAMPLE_RATE } from "./protocol.js";
import { CAPTURE_PROCESSOR, CAPTURE_WORKLET, addWorklet } from "./worklets.js";

export interface CaptureHandlers {
  /** One window of 512 samples at 16 kHz. */
  onFrame: (pcm: Int16Array) => void;
  /** Root mean square of the input, about ten times a second. */
  onLevel?: (rms: number) => void;
  /** The microphone stopped by itself, for example when it was unplugged. */
  onMicrophoneEnded?: () => void;
}

/** Turns a microphone, or any audio node, into 16 kHz mono PCM windows. */
export class Capture {
  readonly context: AudioContext;
  /** Connect a source here to capture it. */
  readonly input: AudioWorkletNode;
  private stream: MediaStream | undefined;
  private source: MediaStreamAudioSourceNode | undefined;
  private readonly handlers: CaptureHandlers;

  private constructor(context: AudioContext, input: AudioWorkletNode, handlers: CaptureHandlers) {
    this.context = context;
    this.input = input;
    this.handlers = handlers;
    input.port.onmessage = (event: MessageEvent) => {
      const data = event.data as { type: string; pcm: ArrayBuffer; rms: number };
      if (data.type === "frame") handlers.onFrame(new Int16Array(data.pcm));
      else if (data.type === "level") handlers.onLevel?.(data.rms);
    };
  }

  static async create(handlers: CaptureHandlers): Promise<Capture> {
    const context = new AudioContext({ latencyHint: "interactive" });
    await addWorklet(context, CAPTURE_WORKLET);
    const input = new AudioWorkletNode(context, CAPTURE_PROCESSOR, { numberOfInputs: 1, numberOfOutputs: 1, outputChannelCount: [1] });
    // A silent path to the destination keeps the node running in every browser.
    const sink = context.createGain();
    sink.gain.value = 0;
    input.connect(sink).connect(context.destination);
    return new Capture(context, input, handlers);
  }

  get microphone(): MediaStreamTrack | undefined {
    return this.stream?.getAudioTracks()[0];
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
      audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true, channelCount: 1, ...constraints },
    });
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
    this.stopMicrophone();
    this.enable(false);
    await this.context.close();
  }
}

export { INPUT_SAMPLE_RATE };
