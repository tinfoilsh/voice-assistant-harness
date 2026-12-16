// The audio worklets, kept as source text so that a page can load them from
// a Blob URL whatever bundler built it.

import { ECHO_CANCELLER } from "./echo.js";

export const CAPTURE_PROCESSOR = "capture-processor";
export const PLAYER_PROCESSOR = "player-processor";

export const CAPTURE_WORKLET = `${ECHO_CANCELLER}
// Capture: resamples whatever the AudioContext runs at to 16 kHz mono PCM16 and posts
// 512-sample frames (32 ms). The same node carries the microphone and any other source.
// With the processor option cancelEcho, a second input carries what the page plays, and the
// echo canceller takes it out of the first. The node's output carries what was captured, as it
// is posted, for an analyser to read: each 16 kHz sample held, HEARD_LEAD samples late so that
// samples that come in blocks go out evenly.
const OUT_RATE = 16000;
const FRAME = 512;
const HEARD_SIZE = 4096;
const HEARD_LEAD = 512;
const ZERO_CROSSINGS = 10;
const PHASES = 64;

class CaptureProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    this.ratio = sampleRate / OUT_RATE;            // input samples per output sample
    const scale = Math.max(1, this.ratio);         // widen the kernel when downsampling
    this.half = Math.ceil(ZERO_CROSSINGS * scale);
    this.taps = 2 * this.half;
    // Windowed-sinc low-pass at 0.45 * output rate, tabulated for PHASES fractional offsets.
    const cutoff = 0.9 / scale;
    this.table = new Float32Array((PHASES + 1) * this.taps);
    for (let phase = 0; phase <= PHASES; phase++) {
      const frac = phase / PHASES;
      let sum = 0;
      for (let tap = 0; tap < this.taps; tap++) {
        const x = tap - this.half + 1 - frac;      // distance from the output instant, in input samples
        const window = 0.5 * (1 + Math.cos(Math.PI * Math.max(-1, Math.min(1, x / this.half))));
        const arg = Math.PI * x * cutoff;
        const value = (Math.abs(arg) < 1e-9 ? 1 : Math.sin(arg) / arg) * window * cutoff;
        this.table[phase * this.taps + tap] = value;
        sum += value;
      }
      for (let tap = 0; tap < this.taps; tap++) this.table[phase * this.taps + tap] /= sum;
    }
    this.history = new Float32Array(this.taps + 4096);
    this.filled = this.taps - 1;                   // start with silence as the filter's past
    this.position = 0;                             // fractional read position inside history
    this.frame = new Int16Array(FRAME);
    this.frameFill = 0;
    this.sent = 0;                                 // 16 kHz samples posted so far
    this.inputFrames = 0;                          // context frames consumed so far
    this.enabled = false;
    this.levelSum = 0;
    this.levelCount = 0;
    this.heard = new Float32Array(HEARD_SIZE);     // what was captured and is still to go out
    this.heardAt = 0;                              // where the next sample goes out from
    this.heardFill = 0;
    this.heardPhase = 0;                           // how far into the sample that is going out
    this.heardFlowing = false;
    this.canceller = options.processorOptions && options.processorOptions.cancelEcho ? new EchoCanceller() : null;
    if (this.canceller) {
      // What the page plays, resampled in step with the microphone, and one block of each.
      this.played = new Float32Array(this.history.length);
      this.near = new Float32Array(EC_BLOCK);
      this.far = new Float32Array(EC_BLOCK);
      this.clean = new Float32Array(EC_BLOCK);
      this.blockFill = 0;
      this.readAt = 0;                             // context frames consumed when readings were last posted
    }
    this.port.onmessage = (event) => {
      if (event.data.type === 'enable') {
        this.enabled = event.data.on;
        if (event.data.on && event.data.reset) {
          this.sent = 0; this.frameFill = 0;
          // The canceller goes on hearing while capture is off, and keeps what it learned.
          if (!this.canceller) { this.position = 0; this.history.fill(0); this.filled = this.taps - 1; }
        }
      }
    };
  }

  // Mixes the channels of an input into a history; an unconnected input is silence.
  take(channels, history, base, length) {
    if (channels && channels.length) {
      const gain = 1 / channels.length;
      for (let i = 0; i < length; i++) {
        let mixed = 0;
        for (let c = 0; c < channels.length; c++) mixed += channels[c][i];
        history[base + i] = mixed * gain;
      }
    } else {
      history.fill(0, base, base + length);
    }
  }

  // One captured sample at 16 kHz, on its way to the page.
  emit(value) {
    const clipped = Math.max(-1, Math.min(1, value));
    this.levelSum += clipped * clipped;
    this.levelCount++;
    if (this.heardFill === HEARD_SIZE) { this.heardAt = (this.heardAt + 1) % HEARD_SIZE; this.heardFill--; }
    this.heard[(this.heardAt + this.heardFill++) % HEARD_SIZE] = clipped;
    this.frame[this.frameFill++] = Math.round(clipped * 32767);
    if (this.frameFill === FRAME) {
      this.sent += FRAME;
      const copy = this.frame.slice();
      // contextTime: when the block holding the frame's last sample was processed.
      this.port.postMessage({ type: 'frame', pcm: copy.buffer, endSample: this.sent,
        contextTime: currentTime + 128 / sampleRate }, [copy.buffer]);
      this.frameFill = 0;
    }
  }

  // Fills the node's output with what was captured.
  render(out) {
    const step = OUT_RATE / sampleRate;
    for (let i = 0; i < out.length; i++) {
      if (!this.heardFlowing && this.heardFill >= HEARD_LEAD) this.heardFlowing = true;
      if (this.heardFill === 0) this.heardFlowing = false;
      if (!this.heardFlowing) { out[i] = 0; continue; }
      out[i] = this.heard[this.heardAt];
      this.heardPhase += step;
      while (this.heardPhase >= 1 && this.heardFill > 0) {
        this.heardPhase -= 1;
        this.heardAt = (this.heardAt + 1) % HEARD_SIZE;
        this.heardFill--;
      }
    }
  }

  process(inputs, outputs) {
    this.capture(inputs);
    if (outputs[0] && outputs[0][0]) this.render(outputs[0][0]);
    return true;
  }

  capture(inputs) {
    const length = 128;
    if (!this.enabled && !this.canceller) return;
    // An unconnected input is silence, so capture time keeps running.
    if (this.filled + length > this.history.length) {
      const from = Math.floor(this.position);
      this.history.copyWithin(0, from, this.filled);
      if (this.canceller) this.played.copyWithin(0, from, this.filled);
      this.filled -= from;
      this.position -= from;
    }
    this.take(inputs[0], this.history, this.filled, length);
    if (this.canceller) this.take(inputs[1], this.played, this.filled, length);
    this.filled += length;
    this.inputFrames += length;

    while (this.position + this.taps <= this.filled) {
      const whole = Math.floor(this.position);
      const phase = Math.round((this.position - whole) * PHASES);
      const offset = phase * this.taps;
      let value = 0;
      for (let tap = 0; tap < this.taps; tap++) value += this.history[whole + tap] * this.table[offset + tap];
      this.position += this.ratio;
      if (!this.canceller) {
        this.emit(value);
        continue;
      }
      let played = 0;
      for (let tap = 0; tap < this.taps; tap++) played += this.played[whole + tap] * this.table[offset + tap];
      this.near[this.blockFill] = value;
      this.far[this.blockFill++] = played;
      if (this.blockFill < EC_BLOCK) continue;
      this.blockFill = 0;
      this.canceller.process(this.near, this.far, this.clean);
      if (this.enabled) for (let i = 0; i < EC_BLOCK; i++) this.emit(this.clean[i]);
    }
    if (this.levelCount >= 1600) {
      this.port.postMessage({ type: 'level', rms: Math.sqrt(this.levelSum / this.levelCount) });
      this.levelSum = 0; this.levelCount = 0;
    }
    if (this.canceller && this.inputFrames - this.readAt >= sampleRate) {
      this.readAt = this.inputFrames;
      this.port.postMessage({ type: 'echo', readings: this.canceller.readings() });
    }
  }
}

registerProcessor('capture-processor', CaptureProcessor);
`;

export const PLAYER_WORKLET = `// Playback: a jitter buffer for one response at a time. It counts the source samples it has
// actually rendered, so "played" is an acknowledgement from the audio thread, not a schedule.
// A context that does not run at the source rate gets the source resampled through a
// windowed-sinc low-pass, tabulated for PLAYER_PHASES fractional offsets.
const PLAYER_ZERO_CROSSINGS = 16;
const PLAYER_PHASES = 64;

class PlayerProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this.table = null;
    this.reset(0, sampleRate, 0);
    this.active = false;
    this.port.onmessage = (event) => this.onMessage(event.data);
  }

  // The resampling filter for a source that is not at the context's rate, and the source
  // samples it spans: the last is the one ahead, the one before it the current one.
  resample(ratio) {
    if (ratio === this.ratio && this.table) return this.past.fill(0);
    const scale = Math.max(1, ratio);         // widen the kernel when the context is slower
    this.half = Math.ceil(PLAYER_ZERO_CROSSINGS * scale);
    this.taps = 2 * this.half;
    const cutoff = 0.9 / scale;
    this.table = new Float32Array((PLAYER_PHASES + 1) * this.taps);
    for (let phase = 0; phase <= PLAYER_PHASES; phase++) {
      const frac = phase / PLAYER_PHASES;
      let sum = 0;
      for (let tap = 0; tap < this.taps; tap++) {
        const x = tap - this.half + 1 - frac;  // distance from the output instant, in source samples
        const window = 0.5 * (1 + Math.cos(Math.PI * Math.max(-1, Math.min(1, x / this.half))));
        const arg = Math.PI * x * cutoff;
        const value = (Math.abs(arg) < 1e-9 ? 1 : Math.sin(arg) / arg) * window * cutoff;
        this.table[phase * this.taps + tap] = value;
        sum += value;
      }
      for (let tap = 0; tap < this.taps; tap++) this.table[phase * this.taps + tap] /= sum;
    }
    this.past = new Float32Array(this.taps);
  }

  // Takes the sample that became the current one, and the one ahead of it, into the filter's span.
  span(current) {
    const past = this.past, last = past.length - 1;
    past[last] = current;
    past.copyWithin(0, 1);
    past[last] = this.ahead === null ? 0 : this.ahead;
  }

  reset(num, sourceRate, prebufferMs) {
    this.num = num;
    if (sourceRate === sampleRate) this.table = null;
    else this.resample(sourceRate / sampleRate);
    this.ratio = sourceRate / sampleRate;     // source samples per output frame
    this.sourceRate = sourceRate;
    this.prebuffer = Math.round(sourceRate * prebufferMs / 1000);
    this.queue = [];
    this.head = 0;                            // read index inside queue[0]
    this.buffered = 0;                        // source samples queued and not yet consumed
    this.received = 0;
    this.played = 0;                          // source samples consumed
    this.fraction = 0;
    this.current = 0;
    this.ahead = null;
    this.primed = false;                      // current holds a real sample
    this.playing = false;
    this.started = false;
    this.ended = false;
    this.drained = false;
    this.underruns = 0;
    this.gapFrames = 0;                       // output frames of silence inside the current stall
    this.underrunFrames = 0;
    this.maxGapFrames = 0;
    this.marks = [];
    this.sinceReport = 0;
    this.active = true;
  }

  onMessage(message) {
    if (message.type === 'begin') {
      this.reset(message.num, message.sourceRate, message.prebufferMs);
    } else if (message.type === 'audio' && message.num === this.num && this.active) {
      const samples = new Int16Array(message.pcm);
      this.queue.push(samples);
      this.buffered += samples.length;
      this.received += samples.length;
    } else if (message.type === 'end' && message.num === this.num) {
      this.ended = true;
    } else if (message.type === 'mark' && message.num === this.num) {
      this.marks.push(message.sample);
    } else if (message.type === 'flush') {
      const played = this.num === message.num ? this.played : 0;
      const wasActive = this.active && this.num === message.num && !this.drained;
      if (this.num === message.num) { this.active = false; this.queue = []; this.buffered = 0; this.playing = false; }
      this.port.postMessage({ type: 'flushed', num: message.num, played, wasActive, contextTime: currentTime });
    }
  }

  next() {
    while (this.queue.length && this.head >= this.queue[0].length) { this.queue.shift(); this.head = 0; }
    if (!this.queue.length) return null;
    this.buffered--;
    return this.queue[0][this.head++] / 32768;
  }

  stats(type, extra) {
    return Object.assign({ type, num: this.num, played: this.played, buffered: this.buffered,
      received: this.received, underruns: this.underruns,
      underrunMs: this.underrunFrames * 1000 / sampleRate, maxGapMs: this.maxGapFrames * 1000 / sampleRate,
      contextTime: currentTime }, extra || {});
  }

  process(inputs, outputs) {
    const out = outputs[0][0];
    if (!this.active || this.drained) return true;
    for (let i = 0; i < out.length; i++) {
      if (!this.playing) {
        if (this.buffered >= Math.max(1, this.prebuffer) || (this.ended && this.buffered > 0)) {
          this.playing = true;
          if (this.gapFrames) {
            this.maxGapFrames = Math.max(this.maxGapFrames, this.gapFrames);
            this.port.postMessage(this.stats('resumed', { gapMs: this.gapFrames * 1000 / sampleRate }));
            this.gapFrames = 0;
          }
        } else {
          if (this.ended && this.buffered === 0) {
            this.drained = true;
            this.port.postMessage(this.stats('drained', { contextTime: currentTime + i / sampleRate }));
            return true;
          }
          if (this.started) { this.gapFrames++; this.underrunFrames++; }
          continue;                           // silence while (re)buffering
        }
      }
      if (!this.primed) {
        const first = this.next();
        if (first === null) { this.stall(); continue; }
        this.current = first; this.ahead = this.next(); this.primed = true; this.fraction = 0;
        if (this.table) this.span(first);
      }
      if (!this.started) {
        this.started = true;
        this.port.postMessage(this.stats('started', { contextTime: currentTime + i / sampleRate }));
      }
      if (this.table) {
        const offset = Math.round(this.fraction * PLAYER_PHASES) * this.taps;
        let value = 0;
        for (let tap = 0; tap < this.taps; tap++) value += this.past[tap] * this.table[offset + tap];
        out[i] = value;
      } else {
        out[i] = this.current;
      }
      this.fraction += this.ratio;
      while (this.fraction >= 1) {
        this.fraction -= 1;
        this.played++;
        if (this.marks.length && this.played >= this.marks[0]) {
          const sample = this.marks.shift();
          this.port.postMessage(this.stats('mark', { sample, contextTime: currentTime + i / sampleRate }));
        }
        const following = this.ahead === null ? this.next() : this.ahead;
        if (following === null) { this.primed = false; this.stall(); break; }
        this.current = following;
        this.ahead = this.next();
        if (this.table) this.span(following);
      }
    }
    this.sinceReport += out.length;
    if (this.sinceReport >= sampleRate / 10) {
      this.sinceReport = 0;
      this.port.postMessage(this.stats('progress'));
    }
    return true;
  }

  stall() {
    this.playing = false;
    if (!this.ended) {
      this.underruns++;
      this.port.postMessage(this.stats('underrun'));
    }
  }
}

registerProcessor('player-processor', PlayerProcessor);
`;

/**
 * Adds a worklet to an audio context: from `file`, where the page serves the
 * worklet's source itself, or else from a Blob URL of the source, which a
 * content security policy that keeps scripts to the page's origin refuses.
 */
export async function addWorklet(context: BaseAudioContext, source: string, file?: string | URL): Promise<void> {
  if (file !== undefined) {
    await context.audioWorklet.addModule(file);
    return;
  }
  const url = URL.createObjectURL(new Blob([source], { type: "text/javascript" }));
  try {
    await context.audioWorklet.addModule(url);
  } finally {
    URL.revokeObjectURL(url);
  }
}
