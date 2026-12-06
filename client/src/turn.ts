import * as ort from "onnxruntime-web/wasm";

import { MEL_BANDS, MEL_FRAMES, whisperFeatures } from "./logmel.js";
import { openModel, type DetectorOptions } from "./vad.js";

/** Judges from the sound of a turn whether its speaker has finished, in the page. */
export class TurnDetector {
  private readonly session: ort.InferenceSession;

  private constructor(session: ort.InferenceSession) {
    this.session = session;
  }

  /** `modelURL` is where the page serves `smart-turn-v3.2-cpu.onnx`. */
  static async create(options: DetectorOptions): Promise<TurnDetector> {
    return new TurnDetector(await openModel(options));
  }

  /** The probability that the turn is complete, from its audio so far; the model reads the last 8 s. */
  async probability(audio: Int16Array): Promise<number> {
    return this.score(whisperFeatures(Float32Array.from(audio, (sample) => sample / 32768)));
  }

  /** The same from the features of `whisperFeatures`. */
  async score(features: Float32Array): Promise<number> {
    const [input, output] = [this.session.inputNames[0]!, this.session.outputNames[0]!];
    const result = await this.session.run({ [input]: new ort.Tensor("float32", features, [1, MEL_BANDS, MEL_FRAMES]) });
    const data = result[output]?.data as Float32Array | undefined;
    if (!data) throw new Error("the turn detector returned no result");
    return Number(data[0]);
  }

  async close(): Promise<void> {
    await this.session.release();
  }
}
