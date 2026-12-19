import { vi } from "vitest";

/** A microphone track as a test's browser gives one. */
export interface Track {
  stop: ReturnType<typeof vi.fn>;
  onended: (() => void) | null;
}

/**
 * Stands in for the audio of a browser where the tests run: contexts and
 * worklet nodes that do nothing, and a microphone the test grants when it
 * chooses to.
 */
export function stubAudio() {
  const node = () => ({ connect: (to: unknown) => to, disconnect: () => {}, gain: { value: 1 } });
  const contexts: { closed: boolean }[] = [];
  class FakeAudioContext {
    closed = false;
    readonly sampleRate = 48000;
    readonly destination = node();
    readonly audioWorklet = { addModule: async () => {} };
    constructor() {
      contexts.push(this);
    }
    createGain = node;
    createAnalyser = node;
    createMediaStreamSource = node;
    async resume() {}
    async close() {
      this.closed = true;
    }
  }
  class FakeAudioWorkletNode {
    readonly port = { postMessage: () => {}, onmessage: null };
    connect = (to: unknown) => to;
    disconnect = () => {};
  }
  const asked: ((track: Track) => void)[] = [];
  const getUserMedia = vi.fn(
    () =>
      new Promise<{ getTracks(): Track[]; getAudioTracks(): Track[] }>((resolve) => {
        asked.push((track) => resolve({ getTracks: () => [track], getAudioTracks: () => [track] }));
      }),
  );
  vi.stubGlobal("AudioContext", FakeAudioContext);
  vi.stubGlobal("AudioWorkletNode", FakeAudioWorkletNode);
  vi.stubGlobal("navigator", { mediaDevices: { getUserMedia } });
  return {
    contexts,
    getUserMedia,
    /** Gives the page the microphone it asked for longest ago, and returns its track. */
    grant(): Track {
      const track: Track = { stop: vi.fn(), onended: null };
      asked.shift()!(track);
      return track;
    },
  };
}
