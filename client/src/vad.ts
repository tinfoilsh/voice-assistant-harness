import * as ort from "onnxruntime-web/wasm";

import { INPUT_SAMPLE_RATE } from "./protocol.js";
import { WINDOW_SAMPLES } from "./endpointer.js";

/** Samples of the previous window that Silero reads before each window. */
const CONTEXT_SAMPLES = 64;
const STATE_SHAPE = [2, 1, 128] as const;
const STATE_SIZE = STATE_SHAPE[0] * STATE_SHAPE[1] * STATE_SHAPE[2];

export interface DetectorOptions {
  /** Where the page serves the detector's model from this package's assets. */
  modelURL: string;
  /** Where the page serves onnxruntime-web's `ort-wasm-simd-threaded.wasm`. */
  wasmURL: string;
}

/** Opens a model on the WebAssembly runtime that the page serves. */
export async function openModel(options: DetectorOptions): Promise<ort.InferenceSession> {
  ort.env.wasm.wasmPaths = { wasm: new URL(options.wasmURL, location.href).href };
  // One thread needs no cross-origin isolation.
  ort.env.wasm.numThreads = 1;
  return ort.InferenceSession.create(options.modelURL, { executionProviders: ["wasm"] });
}

/** Scores how likely each window of audio is speech, in the page. */
export class SpeechDetector {
  private readonly session: ort.InferenceSession;
  private readonly rate = new ort.Tensor("int64", BigInt64Array.from([BigInt(INPUT_SAMPLE_RATE)]), []);
  private state = new Float32Array(STATE_SIZE);
  private context = new Float32Array(CONTEXT_SAMPLES);

  private constructor(session: ort.InferenceSession) {
    this.session = session;
  }

  /** `modelURL` is where the page serves `silero_vad.onnx`. */
  static async create(options: DetectorOptions): Promise<SpeechDetector> {
    return new SpeechDetector(await openModel(options));
  }

  reset(): void {
    this.state = new Float32Array(STATE_SIZE);
    this.context = new Float32Array(CONTEXT_SAMPLES);
  }

  async probability(window: Int16Array): Promise<number> {
    if (window.length !== WINDOW_SAMPLES) throw new Error(`a detection window holds ${WINDOW_SAMPLES} samples`);
    const input = new Float32Array(CONTEXT_SAMPLES + WINDOW_SAMPLES);
    input.set(this.context);
    for (let index = 0; index < WINDOW_SAMPLES; index++) input[CONTEXT_SAMPLES + index] = (window[index] ?? 0) / 32768;
    const result = await this.session.run({
      input: new ort.Tensor("float32", input, [1, input.length]),
      state: new ort.Tensor("float32", this.state, [...STATE_SHAPE]),
      sr: this.rate,
    });
    const [output, state] = this.session.outputNames.map((name) => result[name]);
    if (!output || !state) throw new Error("the speech detector returned no result");
    this.state = Float32Array.from(state.data as Float32Array);
    this.context = input.slice(-CONTEXT_SAMPLES);
    return Number((output.data as Float32Array)[0]);
  }

  async close(): Promise<void> {
    await this.session.release();
  }
}
