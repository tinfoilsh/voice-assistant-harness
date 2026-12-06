// The audio worklets, kept as source text so that a page can load them from
// a Blob URL whatever bundler built it.

export const CAPTURE_PROCESSOR = "capture-processor";
export const PLAYER_PROCESSOR = "player-processor";

export const CAPTURE_WORKLET = `// Capture: resamples whatever the AudioContext runs at to 16 kHz mono PCM16 and posts
// 512-sample frames (32 ms). The same node carries the microphone and any other source.
const OUT_RATE = 16000;
const FRAME = 512;
const ZERO_CROSSINGS = 10;
const PHASES = 64;

class CaptureProcessor extends AudioWorkletProcessor {
  constructor() {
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
    this.port.onmessage = (event) => {
      if (event.data.type === 'enable') {
        this.enabled = event.data.on;
        if (event.data.on && event.data.reset) {
          this.sent = 0; this.frameFill = 0; this.position = 0;
          this.history.fill(0); this.filled = this.taps - 1;
        }
      }
    };
  }

  process(inputs) {
    const channels = inputs[0];
    const length = 128;
    if (!this.enabled) return true;
    // Mix all connected channels; an unconnected input is silence, so capture time keeps running.
    if (this.filled + length > this.history.length) {
      const keep = this.filled - Math.floor(this.position);
      this.history.copyWithin(0, Math.floor(this.position), this.filled);
      this.filled = keep;
      this.position -= Math.floor(this.position);
    }
    const base = this.filled;
    if (channels && channels.length) {
      const gain = 1 / channels.length;
      for (let i = 0; i < length; i++) {
        let mixed = 0;
        for (let c = 0; c < channels.length; c++) mixed += channels[c][i];
        this.history[base + i] = mixed * gain;
      }
    } else {
      this.history.fill(0, base, base + length);
    }
    this.filled += length;
    this.inputFrames += length;

    let sumSquares = 0;
    let produced = 0;
    while (this.position + this.taps <= this.filled) {
      const whole = Math.floor(this.position);
      const phase = Math.round((this.position - whole) * PHASES);
      const offset = phase * this.taps;
      let value = 0;
      for (let tap = 0; tap < this.taps; tap++) value += this.history[whole + tap] * this.table[offset + tap];
      this.position += this.ratio;
      const clipped = Math.max(-1, Math.min(1, value));
      sumSquares += clipped * clipped;
      produced++;
      this.frame[this.frameFill++] = Math.round(clipped * 32767);
      if (this.frameFill === FRAME) {
        this.sent += FRAME;
        const copy = this.frame.slice();
        // contextTime: when the block holding the frame's last sample was processed.
        this.port.postMessage({ type: 'frame', pcm: copy.buffer, endSample: this.sent,
          contextTime: currentTime + length / sampleRate }, [copy.buffer]);
        this.frameFill = 0;
      }
    }
    this.levelSum += sumSquares;
    this.levelCount += produced;
    if (this.levelCount >= 1600) {
      this.port.postMessage({ type: 'level', rms: Math.sqrt(this.levelSum / this.levelCount) });
      this.levelSum = 0; this.levelCount = 0;
    }
    return true;
  }
}

registerProcessor('capture-processor', CaptureProcessor);
`;

export const PLAYER_WORKLET = `// Playback: a jitter buffer for one response at a time. It counts the source samples it has
// actually rendered, so "played" is an acknowledgement from the audio thread, not a schedule.
class PlayerProcessor extends AudioWorkletProcessor {
  constructor() {
    super();
    this.reset(0, sampleRate, 0);
    this.active = false;
    this.port.onmessage = (event) => this.onMessage(event.data);
  }

  reset(num, sourceRate, prebufferMs) {
    this.num = num;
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
      }
      if (!this.started) {
        this.started = true;
        this.port.postMessage(this.stats('started', { contextTime: currentTime + i / sampleRate }));
      }
      // Linear interpolation only matters when the context could not run at the source rate.
      out[i] = this.ahead === null ? this.current : this.current + (this.ahead - this.current) * this.fraction;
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

/** Adds a worklet's source to an audio context. */
export async function addWorklet(context: BaseAudioContext, source: string): Promise<void> {
  const url = URL.createObjectURL(new Blob([source], { type: "text/javascript" }));
  try {
    await context.audioWorklet.addModule(url);
  } finally {
    URL.revokeObjectURL(url);
  }
}
