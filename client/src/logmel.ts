import { INPUT_SAMPLE_RATE } from "./protocol.js";

/** Audio the end-of-turn model reads: the last 8 s. */
export const TURN_SAMPLES = 8 * INPUT_SAMPLE_RATE;
/** Whisper analyzes 25 ms frames every 10 ms in 80 mel bands up to half the sample rate. */
const FRAME_SAMPLES = 400;
const HOP_SAMPLES = 160;
const BINS = FRAME_SAMPLES / 2 + 1;
const MAX_HERTZ = INPUT_SAMPLE_RATE / 2;
export const MEL_BANDS = 80;
export const MEL_FRAMES = TURN_SAMPLES / HOP_SAMPLES;
/** Slaney's mel scale: 200/3 Hz per mel below 1 kHz, 27 mels per factor of 6.4 above. */
const HERTZ_PER_MEL = 200 / 3;
const LOG_HERTZ = 1000;
const LOG_STEP = Math.log(6.4) / 27;
/** The smallest energy of a band, and how far below their loudest value the features reach, in powers of ten. */
const ENERGY_FLOOR = 1e-10;
const RANGE = 8;
/** Whisper shifts its log energies by four and divides them by four. */
const SHIFT = 4;
const SCALE = 4;
/** Added to the audio's variance, so that silence is not divided by zero. */
const VARIANCE_FLOOR = 1e-7;

function melToHertz(mel: number): number {
  const hertz = mel * HERTZ_PER_MEL;
  return hertz < LOG_HERTZ ? hertz : LOG_HERTZ * Math.exp(LOG_STEP * (mel - LOG_HERTZ / HERTZ_PER_MEL));
}

function hertzToMel(hertz: number): number {
  return hertz < LOG_HERTZ ? hertz / HERTZ_PER_MEL : LOG_HERTZ / HERTZ_PER_MEL + Math.log(hertz / LOG_HERTZ) / LOG_STEP;
}

/** One triangular mel filter: its weights for the frequency bins from `first` on. */
interface Band {
  first: number;
  weights: Float64Array;
}

/** The mel filters, each scaled to unit area as Slaney's are. */
function melBands(): Band[] {
  const step = hertzToMel(MAX_HERTZ) / (MEL_BANDS + 1);
  const edges = Array.from({ length: MEL_BANDS + 2 }, (_, index) => melToHertz(index * step));
  const bands: Band[] = [];
  for (let band = 0; band < MEL_BANDS; band++) {
    const [low, peak, high] = [edges[band]!, edges[band + 1]!, edges[band + 2]!];
    const weights: number[] = [];
    let first = 0;
    for (let bin = 0; bin < BINS; bin++) {
      const hertz = (bin * MAX_HERTZ) / (BINS - 1);
      const weight = Math.min((hertz - low) / (peak - low), (high - hertz) / (high - peak)) * (2 / (high - low));
      if (weight <= 0) continue;
      if (weights.length === 0) first = bin;
      weights.push(weight);
    }
    bands.push({ first, weights: Float64Array.from(weights) });
  }
  return bands;
}

/** A discrete Fourier transform of real input, for a size with small prime factors. */
class Fourier {
  private readonly size: number;
  private readonly factors: number[] = [];
  private readonly cos: Float64Array;
  private readonly sin: Float64Array;
  private readonly partRe: Float64Array;
  private readonly partIm: Float64Array;

  constructor(size: number) {
    this.size = size;
    for (let rest = size, factor = 2; rest > 1; factor++) {
      for (; rest % factor === 0; rest /= factor) this.factors.push(factor);
    }
    this.cos = Float64Array.from({ length: size }, (_, index) => Math.cos((2 * Math.PI * index) / size));
    this.sin = Float64Array.from({ length: size }, (_, index) => -Math.sin((2 * Math.PI * index) / size));
    this.partRe = new Float64Array(Math.max(...this.factors));
    this.partIm = new Float64Array(Math.max(...this.factors));
  }

  /** Writes the transform of `input` to `re` and `im`, which hold `size` values each. */
  transform(input: Float64Array, re: Float64Array, im: Float64Array): void {
    this.combine(input, 0, 1, re, im, 0, 0, this.size);
  }

  /**
   * Transforms the `length` inputs found every `stride` values from `from` into the outputs from `to` on:
   * one transform per interleaved part, as many as this `level`'s factor, added up with their phase shifts.
   */
  private combine(input: Float64Array, from: number, stride: number, re: Float64Array, im: Float64Array, to: number, level: number, length: number): void {
    const parts = this.factors[level]!;
    const each = length / parts;
    for (let part = 0; part < parts; part++) {
      if (each === 1) {
        re[to + part] = input[from + part * stride]!;
        im[to + part] = 0;
      } else {
        this.combine(input, from + part * stride, stride * parts, re, im, to + part * each, level + 1, each);
      }
    }
    const { cos, sin, partRe, partIm, size } = this;
    for (let offset = 0; offset < each; offset++) {
      for (let part = 0; part < parts; part++) {
        partRe[part] = re[to + offset + part * each]!;
        partIm[part] = im[to + offset + part * each]!;
      }
      for (let index = offset; index < length; index += each) {
        let sumRe = partRe[0]!;
        let sumIm = partIm[0]!;
        for (let part = 1, turn = 0; part < parts; part++) {
          turn += stride * index;
          if (turn >= size) turn -= size;
          sumRe += partRe[part]! * cos[turn]! - partIm[part]! * sin[turn]!;
          sumIm += partRe[part]! * sin[turn]! + partIm[part]! * cos[turn]!;
        }
        re[to + index] = sumRe;
        im[to + index] = sumIm;
      }
    }
  }
}

let analysis: { bands: Band[]; fourier: Fourier; window: Float64Array } | undefined;

/**
 * Whisper's log-mel features of the last 8 s of `audio`, with silence in front
 * of a shorter one: 80 bands of 800 frames each, band after band. Each step
 * rounds as Whisper's feature extractor does.
 */
export function whisperFeatures(audio: Float32Array): Float32Array {
  analysis ??= {
    bands: melBands(),
    fourier: new Fourier(FRAME_SAMPLES),
    window: Float64Array.from({ length: FRAME_SAMPLES }, (_, index) => 0.5 - 0.5 * Math.cos((2 * Math.PI * index) / FRAME_SAMPLES)),
  };
  const { bands, fourier, window } = analysis;

  // The audio at zero mean and unit variance, mirrored for half a frame beyond both ends.
  const half = FRAME_SAMPLES / 2;
  const samples = new Float64Array(TURN_SAMPLES + FRAME_SAMPLES);
  const kept = Math.min(audio.length, TURN_SAMPLES);
  const start = half + TURN_SAMPLES - kept;
  let sum = 0;
  for (let index = 0; index < kept; index++) sum += audio[audio.length - kept + index]!;
  const mean = Math.fround(sum / TURN_SAMPLES);
  let squares = mean * mean * (TURN_SAMPLES - kept);
  for (let index = 0; index < kept; index++) squares += (audio[audio.length - kept + index]! - mean) ** 2;
  const deviation = Math.fround(Math.sqrt(Math.fround(squares / TURN_SAMPLES + VARIANCE_FLOOR)));
  samples.fill(Math.fround(-mean / deviation), half, start);
  for (let index = 0; index < kept; index++) {
    samples[start + index] = Math.fround(Math.fround(audio[audio.length - kept + index]! - mean) / deviation);
  }
  for (let index = 1; index <= half; index++) {
    samples[half - index] = samples[half + index]!;
    samples[half + TURN_SAMPLES - 1 + index] = samples[half + TURN_SAMPLES - 1 - index]!;
  }

  const features = new Float32Array(MEL_BANDS * MEL_FRAMES);
  const frame = new Float64Array(FRAME_SAMPLES);
  const re = new Float64Array(FRAME_SAMPLES);
  const im = new Float64Array(FRAME_SAMPLES);
  const power = new Float64Array(BINS);
  let loudest = -Infinity;
  for (let index = 0; index < MEL_FRAMES; index++) {
    for (let sample = 0; sample < FRAME_SAMPLES; sample++) frame[sample] = samples[index * HOP_SAMPLES + sample]! * window[sample]!;
    fourier.transform(frame, re, im);
    for (let bin = 0; bin < BINS; bin++) power[bin] = Math.fround(re[bin]!) ** 2 + Math.fround(im[bin]!) ** 2;
    for (let band = 0; band < MEL_BANDS; band++) {
      const { first, weights } = bands[band]!;
      let energy = 0;
      for (let bin = 0; bin < weights.length; bin++) energy += weights[bin]! * power[first + bin]!;
      const level = Math.fround(Math.log10(Math.max(energy, ENERGY_FLOOR)));
      features[band * MEL_FRAMES + index] = level;
      if (level > loudest) loudest = level;
    }
  }
  const floor = Math.fround(loudest - RANGE);
  for (let index = 0; index < features.length; index++) {
    features[index] = Math.fround(Math.max(features[index]!, floor) + SHIFT) / SCALE;
  }
  return features;
}
