/** Rate of the mono 16-bit PCM a client sends. */
export const INPUT_SAMPLE_RATE = 16000;
/** Rate of the mono 16-bit PCM a client plays. */
export const OUTPUT_SAMPLE_RATE = 24000;

/** One entry of a conversation, in the chat completions format. */
export interface Message {
  role: string;
  content: string | null;
  tool_calls?: ToolCall[];
  tool_call_id?: string;
}

export interface ToolCall {
  id: string;
  type: string;
  function: { name: string; arguments: string };
}

/** What a client chooses for its session. */
export interface Config {
  instructions: string;
  model: string;
  reasoning_effort: string;
  transcriber: string;
  speech_model: string;
  voice: string;
  speed: number;
  /** Function definitions in the chat completions format. */
  tools: unknown[] | null;
  /**
   * Answer only the spoken turns meant for the assistant: `gate_model` judges
   * each turn, and the assistant speaks from the probability `gate_threshold`
   * on. It reads the turn and the `gate_context` lines said before it. `name`
   * is what people call the assistant.
   */
  gate: boolean;
  gate_model: string;
  gate_threshold: number;
  gate_context: number;
  name: string;
  /**
   * Tell the people who speak apart by their voices: each spoken turn names
   * its speakers, numbered in the order they were first heard. The service
   * leaves it off when it has no diarizer.
   */
  diarize: boolean;
}

/** Changes the settings it names; `messages` replaces the conversation so far. */
export type ConfigUpdate = Partial<Config> & { messages?: Message[] };

export type ClientEvent =
  | { type: "session.update"; session?: ConfigUpdate; credential?: string }
  | { type: "audio"; audio: string }
  | { type: "segment.end"; discard?: boolean }
  | { type: "turn.end" }
  | { type: "text"; text: string }
  | { type: "response.cancel"; response: string; played_samples?: number; reason?: "stop" | "barge_in" }
  | { type: "playback"; response: string; played_samples: number; started?: boolean; drained?: boolean; stopped?: boolean }
  | { type: "tool.result"; call: string; output: string };

/** How a reply ended and what of it the caller heard. */
export interface Summary {
  status: "completed" | "interrupted" | "error";
  reason: string;
  text_generated: string;
  text_heard: string;
  heard_all: boolean;
  heard_text_is_estimate: boolean;
  position_source: string;
  played_samples: number;
  audio_samples: number;
  onset_sample: number | null;
  tool_calls: string[] | null;
  config: Config;
  reasoning_tokens: number;
  timings_ms: Record<string, number>;
}

export type ServerEvent =
  | { type: "session.ready"; config: Config }
  | { type: "session.updated"; config: Config }
  | { type: "recognizer"; state: "connecting" | "ready" | "error"; message?: string }
  | { type: "transcript.partial"; turn: number; text: string }
  | { type: "diarizer"; state: "connecting" | "ready" | "error"; message?: string }
  /** `speakers` is who spoke in the turn, the one who spoke most first; absent when unknown. */
  | { type: "transcript.final"; turn?: number; text: string; source: "spoken" | "typed"; speakers?: number[] }
  | { type: "turn.dropped"; turn: number; reason: string }
  /** The gate found a turn was not meant for the assistant: it was heard and is not answered. */
  | { type: "turn.passed"; turn: number; reason: string; probability?: number }
  | { type: "response.start"; response: string; config: Config; turn?: number; merged?: boolean; probability?: number; reason?: string }
  | { type: "response.reasoning"; response: string; delta: string }
  | { type: "response.text"; response: string; delta: string }
  | { type: "tool.call"; response: string; call: ToolCall }
  | { type: "audio"; response: string; audio: string; first_sample?: number }
  | { type: "audio.onset"; response: string; sample: number }
  | { type: "audio.end"; response: string; samples: number }
  | { type: "playback.stop"; response: string }
  | { type: "response.done"; response: string; done: Summary }
  | { type: "history"; messages?: Message[]; reason: string }
  | { type: "notice"; message: string }
  | { type: "error"; scope: string; message: string; turn?: number };
