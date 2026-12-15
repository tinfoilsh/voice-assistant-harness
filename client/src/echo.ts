// The echo canceller of the capture worklet, kept as source text like the
// worklet it runs in, so that a page can load it whatever bundler built it.
// The tests build the class from this same text.

/** Samples the canceller takes and returns at a time, at 16 kHz. */
export const ECHO_BLOCK = 256;

/** What the echo canceller tells of its work, about once a second. */
export interface EchoReadings {
  /** Whether it has learned the way from the loudspeaker to the microphone. */
  learned: boolean;
  /** The assistant's audio it took to learn it, or null while it has not. */
  learnedAfterMs: number | null;
  /** How much of what the microphone hears while the assistant speaks its filter removes. */
  removedDb: number;
  /** How long after it is played the echo arrives at its strongest; the filter spans 256 ms. */
  delayMs: number;
  /** How often the output opened for a talker while the assistant spoke. */
  opened: number;
}

export const ECHO_CANCELLER = `// Takes the assistant's own voice out of what the microphone hears, so that a page can open
// the microphone without the browser's echo cancellation, which on some devices plays everything
// through a telephone path. It hears two signals at 16 kHz, in step: the microphone, and what the
// page is playing (the far end). Three stages:
//   1. An adaptive filter in the frequency domain models the way from the loudspeaker to the
//      microphone, 256 ms of it, and subtracts its estimate of the echo. A second copy of the
//      filter does the learning; the one in use only takes over what has proved better, so that
//      the user talking over the assistant does not spoil it.
//   2. What a linear filter cannot model (a small loudspeaker distorts) is turned down band by
//      band, by as much as the echo estimate says is left.
//   3. While the assistant speaks and nobody else does, the output is closed altogether: a speech
//      detector downstream hears nothing of the assistant.
// The output is 16 ms late.
const EC_BLOCK = 256;
const EC_SIZE = 512;
const EC_BINS = 257;
// The filter's length in blocks of 16 ms.
const EC_PARTITIONS = 16;
// How far the learning filter moves at each block, of the full step. A band of the far end
// that holds less than EC_REGULAR of the usual power around it moves it less: at the quiet
// start of a word, and between the harmonics of a voice, the room's noise would be learned
// instead. The usual power is that of the EC_AROUND bands on each side; before any far end was
// heard it is taken to be EC_USUAL_START, that of quiet speech.
const EC_STEP = 1;
const EC_REGULAR = 0.1;
const EC_AROUND = 8;
const EC_USUAL_RATE = 0.01;
const EC_USUAL_START = 1;
// The far end is playing above this power for a block, and its echo may last this many blocks after.
const EC_FAR_FLOOR = 1e-7;
const EC_TAIL_BLOCKS = EC_PARTITIONS + 4;
// The two filters are compared by their errors' energy over the last blocks, each block
// counting EC_PATH_KEEP of the one after it. The learning filter takes over when its error is
// EC_BETTER of the other's, and is set back to the filter in use when it is EC_WORSE times
// it, EC_PATH_BLOCKS after the last change at the earliest. While someone seems to talk, the
// learning filter may have learned a little of their voice by chance: it then takes over only at
// EC_BETTER_TALK. For EC_FRESH_BLOCKS after a take-over the filter in use is still finding the
// echo path.
const EC_PATH_KEEP = 0.85;
const EC_PATH_BLOCKS = 4;
const EC_BETTER = 0.7;
const EC_BETTER_TALK = 0.25;
const EC_WORSE = 2;
const EC_FRESH_BLOCKS = 12;
// The filter has learned the echo path once it removes this much for this many blocks. Until
// then the output stays closed while the far end plays, for EC_WARM_BLOCKS at least. After that
// it opens, for good, once there seems to be no echo to learn (headphones): once the microphone
// stood above the room's noise, or had in the EC_TAIL_BLOCKS before, in less than EC_WARM_HEARD
// of about the last EC_WARM_BLOCKS the far end played in. An echo that cannot be learned, one
// that arrives after the filter's 256 ms for example, keeps it closed.
const EC_LEARNED = 4;
const EC_LEARNED_BLOCKS = 8;
const EC_WARM_BLOCKS = 125;
const EC_WARM_HEARD = 0.3;
// The filter in use is wrong when, over the last blocks, it makes things this much worse for
// this long: the one it took over from comes back, or, when that was tried, the learning starts
// over.
const EC_LOST = 2;
const EC_LOST_BLOCKS = 10;
// The room's noise in a band is the lowest its smoothed power gets; the estimate may rise by
// EC_NOISE_RISE a block, and a band holds something else once it is EC_NOISE_OVER times above it.
const EC_NOISE_SMOOTH = 0.3;
const EC_NOISE_RISE = 1.005;
const EC_NOISE_OVER = 2;
const EC_NOISE_BLOCKS = 8;
// How much echo the filter leaves is learned as the share of its echo estimate that is still in
// the output, in blocks where the echo stands EC_ECHO_OVER times above the noise. The share
// follows the upper blocks: it rises by EC_LEAK_UP in a block that holds more and falls by
// EC_LEAK_DOWN in one that holds less. While someone seems to talk it only creeps up, so that a
// talker is not taken for echo, and echo taken for a talker is in the end. It is never taken to
// be under EC_LEAK_LEAST.
const EC_ECHO_OVER = 8;
const EC_LEAK_UP = 1.035;
const EC_LEAK_DOWN = 0.989;
const EC_LEAK_CREEP = 1.006;
const EC_LEAK_LEAST = 0.005;
// A room rings on after the filter's 256 ms: the echo a band is taken to hold falls by no more
// than EC_RING a block.
const EC_RING = 0.7;
// The left-over echo expected in a band has a share of the whole echo in it: what is left is
// flatter than the echo, and distortion puts some where the echo has little. Someone talks at
// the near end when, for EC_NEAR_AFTER blocks, the bands that hold EC_NEAR_OVER times what is
// expected hold EC_NEAR times all that is expected above that; the output then stays open for
// EC_NEAR_BLOCKS. A band counts only when the microphone holds EC_NEAR_HEARD times the echo
// estimated there: a loudspeaker that plays loud passages a little lower than the filter learned
// leaves echo in the strongest bands, and with less in the microphone than estimated, not more.
// And it counts with what the learning filter leaves there when that is less: neither filter
// can explain a talker. At least EC_NEAR_BANDS bands must count: when the assistant's pitch
// moves, a filter that has not yet heard that pitch leaves echo in the few bands around it,
// while a talker's voice is in many. Fewer bands will do when the microphone holds
// EC_NEAR_SURELY times the echo estimated in them, and EC_NEAR_PLAYED times the echo that what
// the far end played in them of late could make: that much is not the echo's, even at a pitch
// the filter has not heard. What it could make is what the filter makes of the bands around,
// EC_NEAR_AROUND on each side, at their loudest, by a factor learned at EC_COULD_RATE a block.
// The bands under EC_NEAR_LOW, 125 Hz, do not count: a voice played by a loudspeaker has too
// little there to learn the echo by, and a talker's words are not there.
const EC_SPREAD = 0.25;
const EC_NEAR_OVER = 8;
const EC_NEAR_HEARD = 2;
const EC_NEAR_LOW = 4;
const EC_NEAR_BANDS = 10;
const EC_NEAR_SURELY = 8;
const EC_NEAR_PLAYED = 3;
const EC_NEAR_AROUND = 2;
const EC_COULD_RATE = 0.02;
const EC_NEAR = 1;
const EC_NEAR_AFTER = 2;
// A few bands alone open the output only after EC_NEAR_AFTER_FEW blocks: echo at a pitch that is
// new to the filter is over sooner, and a talker is in many bands by then.
const EC_NEAR_AFTER_FEW = 6;
const EC_NEAR_BLOCKS = 16;
// In the open output, left-over echo is taken out EC_OVER times over.
const EC_OVER = 3;
// No band of the open output is turned down below EC_FLOOR, and the closed output passes EC_CLOSED.
const EC_FLOOR = 0.03;
const EC_CLOSED = 0.001;
// The readings tell how much the filter removes over about the last EC_READ_BLOCKS of echo.
const EC_READ_BLOCKS = 250;
const EC_BLOCK_MS = 16;

class EchoCanceller {
  constructor() {
    const n = EC_SIZE;
    this.rev = new Uint16Array(n);
    for (let i = 0, bits = Math.log2(n); i < n; i++) {
      let r = 0;
      for (let b = 0; b < bits; b++) r |= ((i >> b) & 1) << (bits - 1 - b);
      this.rev[i] = r;
    }
    this.cos = new Float32Array(n / 2);
    this.sin = new Float32Array(n / 2);
    for (let i = 0; i < n / 2; i++) {
      this.cos[i] = Math.cos(2 * Math.PI * i / n);
      this.sin[i] = Math.sin(2 * Math.PI * i / n);
    }
    this.window = new Float32Array(n);
    for (let i = 0; i < n; i++) this.window[i] = Math.sqrt(0.5 - 0.5 * Math.cos(2 * Math.PI * (i + 0.5) / n));
    this.re = new Float32Array(n);
    this.im = new Float32Array(n);
    const taps = EC_PARTITIONS * EC_BINS;
    // The far end: its last two blocks, and the spectra of the last EC_PARTITIONS pairs, newest at head.
    this.far = new Float32Array(n);
    this.farRe = new Float32Array(taps);
    this.farIm = new Float32Array(taps);
    this.farPower = new Float32Array(taps);
    this.norm = new Float32Array(EC_BINS);
    this.farMost = new Float32Array(EC_BINS);
    this.usual = new Float32Array(EC_BINS).fill(EC_USUAL_START);
    this.usualSum = new Float64Array(EC_BINS + 1);
    this.regular = new Float32Array(EC_BINS);
    this.head = 0;
    // The filter in use and the one that learns.
    this.useRe = new Float32Array(taps);
    this.useIm = new Float32Array(taps);
    this.learnRe = new Float32Array(taps);
    this.learnIm = new Float32Array(taps);
    // The filter that was in use before the last take-over, and its leak.
    this.spareRe = new Float32Array(taps);
    this.spareIm = new Float32Array(taps);
    this.spareLeak = 1;
    this.spared = false;
    this.echoUse = new Float32Array(EC_BLOCK);
    this.echoLearn = new Float32Array(EC_BLOCK);
    this.errUse = new Float32Array(EC_BLOCK);
    this.errLearn = new Float32Array(EC_BLOCK);
    this.errRe = new Float32Array(EC_BINS);
    this.errIm = new Float32Array(EC_BINS);
    // The output stage: the last block of the error and of the echo estimate, and the tail to add.
    this.lastErr = new Float32Array(EC_BLOCK);
    this.lastErrLearn = new Float32Array(EC_BLOCK);
    this.lastEcho = new Float32Array(EC_BLOCK);
    this.overlap = new Float32Array(EC_BLOCK);
    this.echoRe = new Float32Array(EC_BINS);
    this.echoIm = new Float32Array(EC_BINS);
    this.echoPower = new Float32Array(EC_BINS);
    this.ring = new Float32Array(EC_BINS);
    // What the filter in use passes of each band, whatever the timing; the echo that could make,
    // and how that has compared with the echo estimated.
    this.passes = new Float32Array(EC_BINS);
    this.could = new Float32Array(EC_BINS);
    this.couldLevel = 0;
    this.echoLevel = 0;
    this.power = new Float32Array(EC_BINS);
    this.learnPower = new Float32Array(EC_BINS);
    this.smooth = new Float32Array(EC_BINS);
    this.noise = new Float32Array(EC_BINS);
    this.leak = 1;
    this.expected = new Float32Array(EC_BINS);
    this.blocks = 0;
    this.tail = 0;
    this.sumUse = 0;
    this.sumLearn = 0;
    this.sumEcho = 0;
    this.sumMic = 0;
    this.since = 0;
    this.fresh = EC_FRESH_BLOCKS;
    this.learnedFor = 0;
    this.lostFor = 0;
    this.learned = false;
    this.warm = 0;
    this.heardFor = 0;
    this.heardShare = 0;
    this.echoless = false;
    this.near = 0;
    this.nearFor = 0;
    this.manyFor = 0;
    // For the readings: the far-end audio it took to learn, what was heard and what the filter
    // left of it, and how often the output opened for a talker.
    this.learnedAfter = -1;
    this.played = 0;
    this.heard = 0;
    this.left = 0;
    this.opened = 0;
  }

  // What a page may show of the canceller's work: whether the echo path is learned and after
  // how much far-end audio, how much the filter removes, where the echo's strongest path lies,
  // and how often the output opened for a talker.
  readings() {
    const re = this.re, im = this.im;
    let peak = 0, at = 0;
    for (let p = 0; p < EC_PARTITIONS; p++) {
      re.set(this.useRe.subarray(p * EC_BINS, (p + 1) * EC_BINS));
      im.set(this.useIm.subarray(p * EC_BINS, (p + 1) * EC_BINS));
      this.inverse();
      for (let i = 0; i < EC_BLOCK; i++) {
        if (Math.abs(re[i]) > peak) { peak = Math.abs(re[i]); at = p * EC_BLOCK + i; }
      }
    }
    return {
      learned: this.learned,
      learnedAfterMs: this.learnedAfter < 0 ? null : this.learnedAfter * EC_BLOCK_MS,
      removedDb: this.left > 0 ? 10 * Math.log10(this.heard / this.left) : 0,
      delayMs: at * EC_BLOCK_MS / EC_BLOCK,
      opened: this.opened,
    };
  }

  // In place, EC_SIZE points.
  transform(re, im, inverse) {
    const n = EC_SIZE, rev = this.rev, cos = this.cos, sin = this.sin;
    for (let i = 0; i < n; i++) {
      const j = rev[i];
      if (j > i) {
        let t = re[i]; re[i] = re[j]; re[j] = t;
        t = im[i]; im[i] = im[j]; im[j] = t;
      }
    }
    for (let size = 2; size <= n; size <<= 1) {
      const half = size >> 1, step = n / size;
      for (let start = 0; start < n; start += size) {
        for (let k = 0, t = 0; k < half; k++, t += step) {
          const wr = cos[t], wi = inverse ? sin[t] : -sin[t];
          const a = start + k, b = a + half;
          const xr = re[b] * wr - im[b] * wi, xi = re[b] * wi + im[b] * wr;
          re[b] = re[a] - xr; im[b] = im[a] - xi;
          re[a] += xr; im[a] += xi;
        }
      }
    }
    if (inverse) for (let i = 0; i < n; i++) { re[i] /= n; im[i] /= n; }
  }

  // The spectrum of a real signal held in this.re, bins 0 to EC_BINS - 1, left in this.re and this.im.
  forward() {
    this.im.fill(0);
    this.transform(this.re, this.im, false);
  }

  // The real signal of the spectrum in bins 0 to EC_BINS - 1 of this.re and this.im.
  inverse() {
    const re = this.re, im = this.im;
    for (let k = 1; k < EC_BINS - 1; k++) { re[EC_SIZE - k] = re[k]; im[EC_SIZE - k] = -im[k]; }
    this.transform(re, im, true);
  }

  // What the filter in use passes of each band: the power of its partitions there.
  measure() {
    this.passes.fill(0);
    for (let p = 0; p < EC_PARTITIONS; p++) {
      for (let k = 0, f = p * EC_BINS; k < EC_BINS; k++) this.passes[k] += this.useRe[f + k] * this.useRe[f + k] + this.useIm[f + k] * this.useIm[f + k];
    }
  }

  // What the filter makes of the far end: its estimate of the echo in the block.
  estimate(filterRe, filterIm, echo) {
    const re = this.re, im = this.im;
    re.fill(0, 0, EC_BINS); im.fill(0, 0, EC_BINS);
    for (let p = 0; p < EC_PARTITIONS; p++) {
      const f = p * EC_BINS, x = ((this.head + p) % EC_PARTITIONS) * EC_BINS;
      for (let k = 0; k < EC_BINS; k++) {
        re[k] += filterRe[f + k] * this.farRe[x + k] - filterIm[f + k] * this.farIm[x + k];
        im[k] += filterRe[f + k] * this.farIm[x + k] + filterIm[f + k] * this.farRe[x + k];
      }
    }
    this.inverse();
    for (let i = 0; i < EC_BLOCK; i++) echo[i] = re[EC_BLOCK + i];
  }

  // Moves the learning filter toward what would have removed its error.
  learn() {
    const re = this.re, im = this.im;
    re.fill(0, 0, EC_BLOCK);
    re.set(this.errLearn, EC_BLOCK);
    this.forward();
    this.errRe.set(re.subarray(0, EC_BINS));
    this.errIm.set(im.subarray(0, EC_BINS));
    for (let k = 0; k < EC_BINS; k++) {
      this.usual[k] += EC_USUAL_RATE * (this.norm[k] - this.usual[k]);
      this.usualSum[k + 1] = this.usualSum[k] + this.usual[k];
    }
    const everywhere = 0.01 * this.usualSum[EC_BINS] / EC_BINS + 1e-9;
    for (let k = 0; k < EC_BINS; k++) {
      const from = Math.max(0, k - EC_AROUND), to = Math.min(EC_BINS, k + EC_AROUND + 1);
      this.regular[k] = EC_REGULAR * ((this.usualSum[to] - this.usualSum[from]) / (to - from) + everywhere);
    }
    for (let p = 0; p < EC_PARTITIONS; p++) {
      const f = p * EC_BINS, x = ((this.head + p) % EC_PARTITIONS) * EC_BINS;
      for (let k = 0; k < EC_BINS; k++) {
        const scale = EC_STEP / (this.norm[k] + this.regular[k]);
        re[k] = (this.farRe[x + k] * this.errRe[k] + this.farIm[x + k] * this.errIm[k]) * scale;
        im[k] = (this.farRe[x + k] * this.errIm[k] - this.farIm[x + k] * this.errRe[k]) * scale;
      }
      // Only the part of the step that belongs to this partition's 16 ms is kept.
      this.inverse();
      re.fill(0, EC_BLOCK);
      this.forward();
      for (let k = 0; k < EC_BINS; k++) { this.learnRe[f + k] += re[k]; this.learnIm[f + k] += im[k]; }
    }
  }

  // The windowed spectrum of the last block and this one, left in this.re and this.im.
  spectrum(last, block) {
    const re = this.re, window = this.window;
    for (let i = 0; i < EC_BLOCK; i++) {
      re[i] = last[i] * window[i];
      re[EC_BLOCK + i] = block[i] * window[EC_BLOCK + i];
    }
    this.forward();
  }

  // One block of the microphone and of the far end in, one block out, EC_BLOCK samples late.
  process(mic, far, out) {
    const re = this.re, im = this.im;
    let farEnergy = 0, micEnergy = 0;
    for (let i = 0; i < EC_BLOCK; i++) { farEnergy += far[i] * far[i]; micEnergy += mic[i] * mic[i]; }
    this.far.copyWithin(0, EC_BLOCK);
    this.far.set(far, EC_BLOCK);
    re.set(this.far);
    this.forward();
    this.head = (this.head + EC_PARTITIONS - 1) % EC_PARTITIONS;
    const newest = this.head * EC_BINS;
    for (let k = 0; k < EC_BINS; k++) {
      this.farRe[newest + k] = re[k]; this.farIm[newest + k] = im[k]; this.farPower[newest + k] = re[k] * re[k] + im[k] * im[k];
    }
    this.norm.fill(0);
    this.farMost.fill(0);
    for (let p = 0; p < EC_PARTITIONS; p++) {
      for (let k = 0, x = p * EC_BINS; k < EC_BINS; k++) {
        this.norm[k] += this.farPower[x + k];
        if (this.farPower[x + k] > this.farMost[k]) this.farMost[k] = this.farPower[x + k];
      }
    }
    if (farEnergy > EC_FAR_FLOOR * EC_BLOCK) this.tail = EC_TAIL_BLOCKS;
    else if (this.tail > 0) this.tail--;
    const playing = this.tail > 0;

    this.estimate(this.useRe, this.useIm, this.echoUse);
    let errUse = 0;
    for (let i = 0; i < EC_BLOCK; i++) { this.errUse[i] = mic[i] - this.echoUse[i]; errUse += this.errUse[i] * this.errUse[i]; }
    if (playing) {
      this.estimate(this.learnRe, this.learnIm, this.echoLearn);
      let errLearn = 0, echoLearn = 0;
      for (let i = 0; i < EC_BLOCK; i++) {
        this.errLearn[i] = mic[i] - this.echoLearn[i];
        errLearn += this.errLearn[i] * this.errLearn[i];
        echoLearn += this.echoLearn[i] * this.echoLearn[i];
      }
      this.learn();
      this.sumUse = EC_PATH_KEEP * this.sumUse + errUse;
      this.sumLearn = EC_PATH_KEEP * this.sumLearn + errLearn;
      this.sumEcho = EC_PATH_KEEP * this.sumEcho + echoLearn;
      this.sumMic = EC_PATH_KEEP * this.sumMic + micEnergy;
      this.since++;
      this.fresh++;
      const better = this.near > 0 || this.nearFor > 0 ? EC_BETTER_TALK : EC_BETTER;
      if (this.since >= EC_PATH_BLOCKS && this.sumLearn < better * this.sumUse) {
        this.spareRe.set(this.useRe); this.spareIm.set(this.useIm);
        this.spareLeak = this.leak;
        this.spared = true;
        this.useRe.set(this.learnRe); this.useIm.set(this.learnIm);
        this.measure();
        // What the filter now in use leaves of its echo estimate.
        this.leak = Math.min(1, Math.max(EC_LEAK_LEAST, this.sumLearn / (this.sumEcho + 1e-20)));
        this.sumUse = this.sumLearn;
        this.since = 0;
        this.fresh = 0;
      } else if (this.since >= EC_PATH_BLOCKS && this.sumLearn > EC_WORSE * this.sumUse) {
        this.learnRe.set(this.useRe); this.learnIm.set(this.useIm);
        this.sumLearn = this.sumUse;
        this.since = 0;
      }
      this.warm++;
      this.played++;
      this.learnedFor = micEnergy > EC_LEARNED * errUse ? this.learnedFor + 1 : 0;
      if (this.learnedFor >= EC_LEARNED_BLOCKS && !this.learned) {
        this.learned = true;
        this.learnedAfter = this.played;
      }
      this.lostFor = this.sumUse > EC_LOST * this.sumMic ? this.lostFor + 1 : 0;
      if (this.lostFor >= EC_LOST_BLOCKS) {
        if (this.spared) {
          this.useRe.set(this.spareRe); this.useIm.set(this.spareIm);
          this.leak = this.spareLeak;
        } else {
          this.useRe.fill(0); this.useIm.fill(0);
          this.leak = 1; this.learned = false; this.warm = 0; this.heardShare = 0; this.echoless = false; this.learnedAfter = -1; this.played = 0;
        }
        this.learnRe.set(this.useRe); this.learnIm.set(this.useIm);
        this.measure();
        this.spared = false;
        this.sumUse = 0; this.sumLearn = 0; this.sumEcho = 0; this.sumMic = 0; this.since = 0;
        this.lostFor = 0; this.learnedFor = 0;
      }
    } else {
      this.errLearn.set(this.errUse);
    }

    // The output stage works on the error's spectrum, with the echo estimate's beside it and
    // the learning filter's error.
    this.spectrum(this.lastErrLearn, this.errLearn);
    for (let k = 0; k < EC_BINS; k++) this.learnPower[k] = re[k] * re[k] + im[k] * im[k];
    this.lastErrLearn.set(this.errLearn);
    this.spectrum(this.lastEcho, this.echoUse);
    let echoTotal = 0;
    let ringTotal = 0;
    for (let k = 0; k < EC_BINS; k++) {
      this.echoRe[k] = re[k]; this.echoIm[k] = im[k];
      this.echoPower[k] = re[k] * re[k] + im[k] * im[k];
      echoTotal += this.echoPower[k];
      this.ring[k] = Math.max(this.echoPower[k], EC_RING * this.ring[k]);
      ringTotal += this.ring[k];
    }
    this.spectrum(this.lastErr, this.errUse);
    this.lastEcho.set(this.echoUse);
    this.lastErr.set(this.errUse);

    let couldTotal = 0;
    for (let k = 0; k < EC_BINS; k++) {
      let most = 0;
      for (let j = Math.max(0, k - EC_NEAR_AROUND); j <= Math.min(EC_BINS - 1, k + EC_NEAR_AROUND); j++) {
        if (this.passes[j] * this.farMost[j] > most) most = this.passes[j] * this.farMost[j];
      }
      this.could[k] = most;
      couldTotal += most;
    }
    if (playing) {
      this.echoLevel += EC_COULD_RATE * (echoTotal - this.echoLevel);
      this.couldLevel += EC_COULD_RATE * (couldTotal - this.couldLevel);
    }
    const scale = this.echoLevel / (this.couldLevel + 1e-20);
    const spread = EC_SPREAD * ringTotal / EC_BINS;
    let errTotal = 0, noiseTotal = 0, expectedTotal = 0, above = 0, bands = 0, surely = 0;
    for (let k = 0; k < EC_BINS; k++) {
      const power = this.power[k] = re[k] * re[k] + im[k] * im[k];
      errTotal += power;
      const smooth = this.smooth[k] += EC_NOISE_SMOOTH * (power - this.smooth[k]);
      this.noise[k] = this.blocks < EC_NOISE_BLOCKS ? smooth : Math.min(smooth, this.noise[k] * EC_NOISE_RISE);
      const echo = this.leak * (this.ring[k] + spread);
      this.expected[k] = echo;
      noiseTotal += this.noise[k];
      if (k < EC_NEAR_LOW) continue;
      const expected = echo + EC_NOISE_OVER * this.noise[k];
      expectedTotal += expected;
      const heardRe = re[k] + this.echoRe[k], heardIm = im[k] + this.echoIm[k];
      const heard = heardRe * heardRe + heardIm * heardIm;
      const unexplained = Math.min(power, this.learnPower[k]);
      if (unexplained > EC_NEAR_OVER * expected && heard > EC_NEAR_HEARD * this.ring[k]) {
        above += unexplained - EC_NEAR_OVER * expected;
        bands++;
        if (heard > EC_NEAR_SURELY * this.ring[k] && heard > EC_NEAR_PLAYED * scale * this.could[k]) surely += unexplained - EC_NEAR_OVER * expected;
      }
    }
    this.blocks++;

    let closed = false;
    if (playing) {
      if (micEnergy * EC_BLOCK > EC_ECHO_OVER * noiseTotal) this.heardFor = EC_TAIL_BLOCKS;
      else if (this.heardFor > 0) this.heardFor--;
      this.heardShare += ((this.heardFor > 0 ? 1 : 0) - this.heardShare) / EC_WARM_BLOCKS;
      if (this.warm >= EC_WARM_BLOCKS && this.heardShare < EC_WARM_HEARD) this.echoless = true;
      const settled = this.learned || this.echoless;
      // An output that holds more than expected is someone talking, unless the filter in use
      // is still finding the echo path: then the excess is echo.
      const finding = this.fresh < EC_FRESH_BLOCKS;
      const many = bands >= EC_NEAR_BANDS && above > EC_NEAR * expectedTotal;
      const talking = many || surely > EC_NEAR * expectedTotal;
      this.nearFor = settled && !finding && talking ? this.nearFor + 1 : 0;
      this.manyFor = settled && !finding && many ? this.manyFor + 1 : 0;
      if (finding) this.near = 0;
      else if (this.manyFor >= EC_NEAR_AFTER || this.nearFor >= EC_NEAR_AFTER_FEW) {
        if (this.near === 0 && this.learned) this.opened++;
        this.near = EC_NEAR_BLOCKS;
      } else if (this.near > 0) this.near--;
      if (this.near === 0) {
        this.heard += (micEnergy - this.heard) / EC_READ_BLOCKS;
        this.left += (errUse - this.left) / EC_READ_BLOCKS;
      }
      if (echoTotal > EC_ECHO_OVER * noiseTotal) {
        if (this.near > 0 || this.nearFor > 0) this.leak *= EC_LEAK_CREEP;
        else this.leak *= errTotal - noiseTotal > this.leak * echoTotal ? EC_LEAK_UP : EC_LEAK_DOWN;
        this.leak = Math.min(1, Math.max(EC_LEAK_LEAST, this.leak));
      }
      closed = !settled || (this.learned && this.near === 0);
    } else {
      this.near = 0;
      this.nearFor = 0;
      this.manyFor = 0;
    }
    if (closed) {
      for (let k = 0; k < EC_BINS; k++) { re[k] *= EC_CLOSED; im[k] *= EC_CLOSED; }
    } else if (playing) {
      for (let k = 0; k < EC_BINS; k++) {
        const gain = Math.max(EC_FLOOR, Math.sqrt(Math.max(0, 1 - EC_OVER * this.expected[k] / (this.power[k] + 1e-12))));
        re[k] *= gain; im[k] *= gain;
      }
    }
    this.inverse();
    for (let i = 0; i < EC_BLOCK; i++) {
      out[i] = this.overlap[i] + re[i] * this.window[i];
      this.overlap[i] = re[EC_BLOCK + i] * this.window[EC_BLOCK + i];
    }
  }
}
`;
