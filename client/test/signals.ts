/** Signals for the tests of what the microphone hears, at 16 kHz. */
export const RATE = 16000;

export function random(seed: number): () => number {
  let state = seed >>> 0;
  return () => {
    state = (state + 0x6d2b79f5) >>> 0;
    let t = state;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

export const power = (samples: Float32Array, from = 0, to = samples.length / RATE) => {
  let sum = 0;
  for (let i = Math.round(from * RATE); i < Math.round(to * RATE); i++) sum += samples[i]! * samples[i]!;
  return sum / Math.round((to - from) * RATE);
};
export const decibels = (ratio: number) => 10 * Math.log10(ratio);

/** Something like a voice: pulses at a wandering pitch and hiss, in syllables with pauses, at -26 dBFS. */
export function voice(seconds: number, pitch: number, seed: number): Float32Array {
  const next = random(seed);
  const out = new Float32Array(seconds * RATE);
  let phase = 0;
  let low = 0;
  for (let i = 0; i < out.length; i++) {
    const time = i / RATE;
    const syllable = Math.max(0, Math.sin(2 * Math.PI * 3.1 * time + seed));
    const speaking = Math.sin(2 * Math.PI * 0.35 * time + seed) > -0.6 ? 1 : 0;
    phase += (pitch * (1 + 0.08 * Math.sin(2 * Math.PI * 0.7 * time))) / RATE;
    const pulse = phase >= 1 ? 8 : 0;
    if (phase >= 1) phase -= 1;
    const hiss = next() - 0.5;
    low += 0.15 * (pulse + hiss - low);
    out[i] = syllable * speaking * (low + 0.3 * hiss);
  }
  const gain = 0.05 / Math.sqrt(power(out));
  return out.map((sample) => sample * gain);
}

/** A way from the loudspeaker to the microphone: taps of [delay in samples, gain]. */
export type Path = [number, number][];
export const NEAR_WALL: Path = [
  [640, 0.6],
  [655, -0.25],
  [700, 0.15],
  [900, 0.08],
  [1500, 0.04],
];
export const MOVED: Path = [
  [610, 0.5],
  [633, 0.3],
  [760, -0.2],
  [1100, 0.06],
];

export function echo(far: Float32Array, path: Path, from = 0, to = far.length): Float32Array {
  const out = new Float32Array(far.length);
  for (const [delay, gain] of path) for (let i = Math.max(from, delay); i < to; i++) out[i] = out[i]! + gain * far[i - delay]!;
  return out;
}

export function hiss(length: number, level: number, seed: number): Float32Array {
  const next = random(seed);
  return Float32Array.from({ length }, () => (next() - 0.5) * level);
}

export function mix(...signals: Float32Array[]): Float32Array {
  const out = new Float32Array(signals[0]!.length);
  for (const signal of signals) for (let i = 0; i < out.length; i++) out[i] = out[i]! + signal[i]!;
  return out;
}

/** `signal`, starting at `seconds`, in a silence of `total` seconds. */
export function at(signal: Float32Array, seconds: number, total: number, gain = 1): Float32Array {
  const out = new Float32Array(total * RATE);
  out.set(
    signal.map((sample) => sample * gain),
    seconds * RATE,
  );
  return out;
}

/** How alike two signals are in a span: 1 for the same signal. */
export function likeness(a: Float32Array, b: Float32Array, from: number, to: number): number {
  let cross = 0;
  for (let i = from * RATE; i < to * RATE; i++) cross += a[i]! * b[i]!;
  return cross / (RATE * (to - from)) / Math.sqrt(power(a, from, to) * power(b, from, to));
}

