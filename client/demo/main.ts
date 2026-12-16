import { SESSION_KEY_FORMAT, SESSION_KEY_ID, sessionKey, VoiceAssistant, type Activity, type AssistantOptions, type EchoReadings, type Item, type Judgment, type Response, type Segment, type ServerEvent, type Session, type SessionUpdate, type Tool, type TurnDetection } from "tinfoil-voice";

const VOICES: Record<string, string[]> = {
  "qwen3-tts": ["serena", "vivian", "aiden", "dylan", "eric", "ryan", "ono_anna", "sohee", "uncle_fu"],
  "voxtral-tts": ["neutral_female", "neutral_male", "casual_female", "casual_male", "cheerful_female"],
};
const THINKING = ["none", "low", "high", "xhigh", "max"];
/** Chat models of the inference router; the last choice of the list asks for any other name. */
const MODELS = ["deepseek-v4-1-flash", "glm-5-3", "kimi-k3-1-pro", "gemma4-31b", "gpt-oss-120b", "llama3-3-70b", "inkling-2-small"];
/** The least thinking of the models that cannot switch it off. */
const LEAST_THINKING: Record<string, string> = { "gpt-oss-120b": "low" };
const leastThinking = (model: string) => LEAST_THINKING[model] ?? "none";
const RETRY_SECONDS = [1, 2, 4, 8];

const $ = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
const now = () => performance.now();

interface ReplyView {
  id: string;
  origin: number;
  fromSpeech: boolean;
  /** The voice and speed the reply is spoken with. */
  voice: string;
  firstAudio?: number;
  playbackStarted?: number;
  generated: string;
  /** The words playback has reached, by item. */
  spoken: Map<string, string>;
  thinking: string;
  bubble: HTMLElement;
  thinkBubble?: HTMLElement;
}

interface Metric {
  reply: string;
  status: string;
  reason: string;
  origin: "speech_end" | "response_start";
  first_audio_ms: number | null;
  playback_started_ms: number | null;
  played_ms: number;
  audio_ms: number;
  text_heard: string;
  text_generated: string;
  response: Response;
}

const notes: string[] = [];
const tools: Tool[] = [
  {
    definition: {
      type: "function",
      name: "get_time",
      description: "Returns the current date and time in an IANA time zone.",
      parameters: { type: "object", properties: { timezone: { type: "string", description: "For example Asia/Tokyo" } }, required: ["timezone"] },
    },
    run: ({ timezone }) => ({
      timezone,
      now: new Intl.DateTimeFormat("en-US", { dateStyle: "full", timeStyle: "short", timeZone: String(timezone) }).format(new Date()),
    }),
  },
  {
    definition: {
      type: "function",
      name: "save_note",
      description: "Saves a short note for the user. Notes stay in this page.",
      parameters: { type: "object", properties: { text: { type: "string" } }, required: ["text"] },
    },
    run: ({ text }) => {
      notes.push(String(text));
      return { saved: true, count: notes.length };
    },
  },
  {
    definition: { type: "function", name: "list_notes", description: "Lists the user's saved notes.", parameters: { type: "object", properties: {} } },
    run: () => ({ notes }),
  },
];

let assistant: VoiceAssistant | undefined;
/** What was chosen here, for the session that follows one that ended. */
/** This page shows what the decision model found and what a reply's steps took, so it asks for them. */
const INCLUDE: Session["include"] = ["response.judgment", "response.metrics"];
let settings: SessionUpdate = { include: INCLUDE };
let history: Item[] = [];
let attempt = 0;
/** The spoken turn that ended last and has no reply yet, and when its speech stopped on this page's clock. */
let spoken: { item: string; speechEnd: number } | undefined;
let lastSpeechEnd = 0;
/** The bubble of each spoken turn, by its item, and the words heard of it so far. */
const turnBubbles = new Map<string, HTMLElement>();
const partials = new Map<string, string>();
/** The parts of a turn by speaker, until the turn's words are complete. */
const turnParts = new Map<string, Segment[]>();
/** The turns each speaker took part in, by the speaker's label, in the order they were first heard. */
const speakerTurns = new Map<string, number>();
/** The diarizer is being connected: its next connection numbers the speakers anew. */
let diarizerConnecting = false;
const replies = new Map<string, ReplyView>();
/** `?echo=own`: this page cancels echo itself. An assistant is made for one or the other, so the choice reloads the page. */
const ECHO_PARAMETER = "echo";
const OWN_ECHO = new URLSearchParams(location.search).get(ECHO_PARAMETER) === "own";
/** `?loudness=2`: replies are played with that gain, of at most MAX_LOUDNESS. */
const LOUDNESS_PARAMETER = "loudness";
const MAX_LOUDNESS = 4;
const LOUDNESS = Math.min(MAX_LOUDNESS, Math.max(0, Number(new URLSearchParams(location.search).get(LOUDNESS_PARAMETER)))) || 1;
const va = {
  /** What the page's echo canceller last told of its work. */
  echo: undefined as EchoReadings | undefined,
  events: [] as (ServerEvent & { at: number; bytes?: number })[],
  metrics: [] as Metric[],
  /** The words of each reply as playback reached them. */
  spoken: [] as { at: number; response_id: string; item_id: string; text: string }[],
  state: { session: "starting", recognizer: "unknown", mic: "off", activity: "idle" as Activity, banner: "" },
  assistant: () => assistant,
  replay,
};
// The handle gives the page's console the key and the words of a session: for development only.
if (import.meta.env.DEV) Object.assign(window, { va });

function setPill(name: "conn" | "asr" | "mic" | "turn", state: string, text: string, title?: string) {
  const pill = $(`pill-${name}`);
  pill.dataset.state = state;
  pill.querySelector("span")!.textContent = text;
  pill.title = title ?? text;
}
function banner(text: string, kind?: "warn") {
  const el = $("banner");
  va.state.banner = text;
  el.hidden = !text;
  el.className = kind ?? "";
  el.textContent = text;
}
function log(kind: string, detail = "") {
  const el = $("log");
  const line = `${(now() / 1000).toFixed(2).padStart(8)}  ${kind}${detail ? `  ${detail}` : ""}\n`;
  el.textContent = (el.textContent + line).split("\n").slice(-400).join("\n");
  el.scrollTop = el.scrollHeight;
}
function bubble(kind: string, text: string, before?: HTMLElement) {
  const el = document.createElement("div");
  el.className = `msg ${kind}`;
  el.textContent = text;
  const box = $("conversation");
  box.insertBefore(el, before ?? null);
  box.scrollTop = box.scrollHeight;
  return el;
}
/** Shows a reply's words: those of a spoken reply that playback has not reached yet are lighter. */
function showWords(reply: ReplyView, written: boolean) {
  const reached = written ? reply.generated.length : [...reply.spoken.values()].reduce((sum, text) => sum + text.length, 0);
  const ahead = document.createElement("span");
  ahead.className = "ahead";
  ahead.textContent = reply.generated.slice(reached);
  reply.bubble.replaceChildren(reply.generated.slice(0, reached), ahead);
}
function addTag(el: HTMLElement, text: string) {
  const tag = document.createElement("span");
  tag.className = "tag";
  tag.textContent = text;
  el.appendChild(tag);
}

function showActivity(activity: Activity) {
  va.state.activity = activity;
  const states: Record<Activity, string> = { idle: "idle", listening: "ok", hearing: "busy", thinking: "busy", speaking: "busy" };
  setPill("turn", states[activity], activity);
  $("headline").textContent = {
    idle: "Press “Start microphone”, type a message, or replay a recording.",
    listening: "Listening. Just talk.",
    hearing: "Hearing you…",
    thinking: "Thinking…",
    speaking: "Speaking. Talk over it or press “Stop response” to interrupt.",
  }[activity];
  if (activity === "speaking") {
    const reply = [...replies.values()].at(-1);
    if (reply && reply.playbackStarted === undefined) reply.playbackStarted = now();
  }
}

/** The choice of the "End of a turn" control that stands for a setting, and the setting for a choice. */
function turnChoice(detection: TurnDetection | null): string {
  if (!detection) return "none";
  return detection.type === "server_vad" ? "server_vad" : `semantic_vad:${detection.eagerness ?? "auto"}`;
}
function turnDetection(choice: string): TurnDetection | null {
  const [type, eagerness] = choice.split(":");
  if (type === "semantic_vad") return { type, eagerness: eagerness as "low" | "medium" | "high" | "auto" };
  return type === "server_vad" ? { type } : null;
}

function showSettings(session: Session) {
  const { input, output } = session.audio;
  const models = $<HTMLSelectElement>("sel-model");
  const listed = MODELS.includes(session.model) ? MODELS : [...MODELS, session.model];
  models.replaceChildren(...listed.map((model) => new Option(model, model)), new Option("other…", ""));
  models.value = session.model;
  $<HTMLSelectElement>("sel-output").value = session.output_modalities[0];
  $<HTMLSelectElement>("sel-tts").value = output.model;
  const voices = $<HTMLSelectElement>("sel-voice");
  voices.replaceChildren(...(VOICES[output.model] ?? [output.voice]).map((voice) => new Option(voice, voice)));
  voices.value = output.voice;
  $<HTMLInputElement>("rng-speed").value = String(output.speed);
  $("speed-value").textContent = `${output.speed.toFixed(2)}×`;
  $<HTMLSelectElement>("sel-think").value = session.reasoning.effort;
  $<HTMLSelectElement>("sel-turns").value = turnChoice(input.turn_detection);
  $<HTMLSelectElement>("sel-respond").value = session.respond;
  $<HTMLSelectElement>("sel-interruptions").value = session.interruptions;
  $<HTMLInputElement>("inp-name").value = session.assistant_name;
  $<HTMLInputElement>("chk-speakers").checked = input.diarization !== null;
  $<HTMLInputElement>("chk-group").checked = input.diarization !== null && session.respond === "when_addressed";
  $("btn-respond").hidden = session.respond !== "on_request";
  $("btn-end-turn").hidden = input.turn_detection !== null;
  settings = {
    model: session.model,
    output_modalities: session.output_modalities,
    reasoning: session.reasoning,
    include: INCLUDE,
    audio: {
      input: { turn_detection: input.turn_detection, diarization: input.diarization },
      output: { model: output.model, voice: output.voice, speed: output.speed },
    },
    assistant_name: session.assistant_name,
    respond: session.respond,
    interruptions: session.interruptions,
  };
}

/** A speaker's label in the speaker's color: the colors go by the order the speakers were first heard. */
function speakerChip(speaker: string, text: string) {
  const chip = document.createElement("span");
  chip.className = "who";
  chip.style.setProperty("--speaker", String([...speakerTurns.keys()].indexOf(speaker) + 1));
  chip.textContent = text;
  return chip;
}

/** Lists the speakers heard so far, each with the turns it took part in. */
function showSpeakers() {
  $("speakers").hidden = speakerTurns.size === 0;
  $("speakers").replaceChildren("Heard so far:", ...[...speakerTurns].map(([speaker, turns]) =>
    speakerChip(speaker, `${speaker} · ${turns} ${turns === 1 ? "turn" : "turns"}`)));
}

function forgetSpeakers() {
  speakerTurns.clear();
  showSpeakers();
}

/** What the decision model found about a turn, in a few words. */
function verdict(judgment?: Judgment): string {
  if (!judgment) return "";
  const parts: string[] = [];
  const probability = (name: string, value?: number) => value !== undefined && parts.push(`${name} ${value.toFixed(2)}`);
  probability("meant for the assistant", judgment.addressed);
  probability("finished", judgment.complete);
  probability("meant to interrupt", judgment.interruption);
  if (judgment.held) parts.push("held open for more");
  if (judgment.note) parts.push(judgment.note);
  return parts.length ? ` (${parts.join(", ")})` : "";
}

const SKIPPED = {
  not_addressed: "not meant for the assistant",
  not_an_interruption: "said over the reply, not meant to stop it",
};
/** Events that come many times a second: they are kept but not written to the log. */
const QUIET = ["response.output_audio.delta", "response.output_audio_transcript.delta", "response.reasoning_text.delta", "conversation.item.input_audio_transcription.delta"];

function onEvent(event: ServerEvent) {
  const at = now();
  // A reply's audio is counted, not kept.
  va.events.push(event.type === "response.output_audio.delta" ? { ...event, at, delta: "", bytes: Math.floor((event.delta.length * 3) / 4) } : { ...event, at });
  if (va.events.length > 5000) va.events.splice(0, 1000);
  if (!QUIET.includes(event.type)) {
    const { type, ...rest } = event as ServerEvent & { session?: unknown };
    delete rest.session;
    log(type, JSON.stringify(rest).slice(0, 300));
  }
  switch (event.type) {
    case "session.created":
    case "session.updated":
      showSettings(event.session);
      break;
    case "service.status":
      if (event.service === "transcription") {
        const shown = { ready: ["ok", "ready"], connecting: ["pending", "connecting…"], error: ["bad", "reconnecting"] }[event.state];
        va.state.recognizer = event.state;
        setPill("asr", shown[0]!, shown[1]!, event.message);
        if (event.state === "error") banner(`Speech recognition is unavailable: ${event.message ?? ""}`, "warn");
        else if (event.state === "ready" && va.state.banner.startsWith("Speech recognition")) banner("");
        break;
      }
      if (event.state === "error") banner(`Speaker labels are unavailable: ${event.message ?? ""}`, "warn");
      else if (event.state === "ready" && va.state.banner.startsWith("Speaker labels")) banner("");
      if (event.state === "ready" && diarizerConnecting && speakerTurns.size) {
        bubble("note", "the speaker labels were connected again: the numbers start over");
        forgetSpeakers();
      }
      diarizerConnecting = event.state === "connecting";
      break;
    case "input_audio_buffer.speech_stopped":
      // The harness names a place in the audio this page sent; the page knows when it sent it.
      if (assistant) lastSpeechEnd = at - (assistant.audioSentMs - event.audio_end_ms);
      break;
    case "input_audio_buffer.committed":
      spoken = { item: event.item_id, speechEnd: lastSpeechEnd };
      break;
    case "conversation.item.input_audio_transcription.delta": {
      const words = (partials.get(event.item_id) ?? "") + event.delta;
      partials.set(event.item_id, words);
      if (!turnBubbles.has(event.item_id)) turnBubbles.set(event.item_id, bubble("user partial", ""));
      turnBubbles.get(event.item_id)!.textContent = words || "…";
      break;
    }
    case "conversation.item.input_audio_transcription.segment":
      turnParts.set(event.item_id, [...(turnParts.get(event.item_id) ?? []), event]);
      break;
    case "conversation.item.input_audio_transcription.completed": {
      partials.delete(event.item_id);
      const parts = turnParts.get(event.item_id);
      turnParts.delete(event.item_id);
      if (!event.transcript) {
        // Nothing was said: the turn is no part of the conversation.
        turnBubbles.get(event.item_id)?.remove();
        turnBubbles.delete(event.item_id);
        if (spoken?.item === event.item_id) spoken = undefined;
        break;
      }
      const el = turnBubbles.get(event.item_id) ?? bubble("user", "");
      turnBubbles.set(event.item_id, el);
      el.className = "msg user";
      el.textContent = event.transcript;
      if (parts) {
        for (const speaker of new Set(parts.map((part) => part.speaker))) {
          if (speaker) speakerTurns.set(speaker, (speakerTurns.get(speaker) ?? 0) + 1);
        }
        // Who said which words: a line for each part of the turn.
        el.replaceChildren(...parts.map((part) => {
          const line = document.createElement("div");
          line.textContent = part.text;
          if (part.speaker) line.prepend(speakerChip(part.speaker, part.speaker));
          return line;
        }));
        showSpeakers();
      }
      break;
    }
    case "conversation.item.input_audio_transcription.failed":
      partials.delete(event.item_id);
      turnBubbles.get(event.item_id)?.remove();
      turnBubbles.delete(event.item_id);
      break;
    case "response.skipped": {
      if (spoken?.item === event.item_id) spoken = undefined;
      const el = turnBubbles.get(event.item_id);
      if (!el) break;
      if (event.reason === "turn_continued") {
        // The words are answered with the ones that followed.
        addTag(el, `the turn went on${verdict(event.judgment)}`);
        break;
      }
      el.classList.add("passed");
      addTag(el, `heard, not answered: ${SKIPPED[event.reason]}${verdict(event.judgment)}`);
      break;
    }
    case "response.created": {
      const turn = spoken;
      spoken = undefined;
      const asked = turn && turnBubbles.get(turn.item);
      if (asked && event.response.judgment) addTag(asked, `answered${verdict(event.response.judgment)}`);
      const output = event.response.output_modalities[0] === "text" ? undefined : assistant?.session.audio.output;
      replies.set(event.response.id, {
        id: event.response.id,
        origin: turn ? turn.speechEnd : at,
        fromSpeech: Boolean(turn),
        voice: output ? output.model.replace("-tts", "") + (output.speed === 1 ? "" : ` ×${output.speed}`) : "text",
        generated: "",
        spoken: new Map(),
        thinking: "",
        bubble: bubble("assistant", ""),
      });
      $<HTMLButtonElement>("btn-stop").disabled = false;
      break;
    }
    case "response.output_text.delta":
    case "response.output_audio_transcript.delta": {
      const reply = replies.get(event.response_id);
      if (!reply) break;
      reply.generated += event.delta;
      showWords(reply, event.type === "response.output_text.delta");
      break;
    }
    case "response.reasoning_text.delta": {
      const reply = replies.get(event.response_id);
      if (!reply) break;
      reply.thinkBubble ??= bubble("thinking", "", reply.bubble);
      reply.thinking += event.delta;
      reply.thinkBubble.textContent = `thinking: ${reply.thinking}`;
      break;
    }
    case "response.function_call_arguments.done": {
      const reply = replies.get(event.response_id);
      bubble("tool", `tool ${event.name}(${event.arguments})`, reply?.bubble);
      break;
    }
    case "response.output_audio.delta": {
      const reply = replies.get(event.response_id);
      if (reply && reply.firstAudio === undefined) reply.firstAudio = at;
      break;
    }
    case "response.done": {
      const reply = replies.get(event.response.id);
      if (!reply) break;
      finish(reply, event.response);
      replies.delete(event.response.id);
      if (replies.size === 0) $<HTMLButtonElement>("btn-stop").disabled = true;
      break;
    }
    case "error":
      bubble("note", `${event.error.code}: ${event.error.message}`);
      // A setting that was refused: the controls show the ones in place again.
      if (event.error.code === "invalid_settings" && assistant) showSettings(assistant.session);
      else if (event.error.type === "server_error") banner(`${event.error.code}: ${event.error.message}`, "warn");
      break;
  }
}

function finish(reply: ReplyView, response: Response) {
  const since = (value?: number) => (value === undefined ? null : Math.round(value - reply.origin));
  const el = reply.bubble;
  const metrics = response.metrics;
  const reason = response.status_details?.reason ?? response.status_details?.error?.message ?? "";
  if (response.status === "completed" && metrics?.heard_all !== false) {
    if (metrics) el.textContent = metrics.text_generated;
  } else if (metrics) {
    const heard = metrics.text_heard.replace(/\.\.\.$/, "");
    el.textContent = heard ? `${heard}… ` : "";
    const rest = metrics.text_generated.startsWith(heard) ? metrics.text_generated.slice(heard.length) : metrics.text_generated;
    if (rest.trim()) {
      const cut = document.createElement("span");
      cut.className = "unheard";
      cut.textContent = rest.trim();
      el.append(cut);
    }
    const how = metrics.heard_text_is_estimate ? "heard part estimated from playback time" : "heard part from completed sentences";
    if (response.output_modalities[0] === "text") addTag(el, `${response.status}${reason ? ` (${reason})` : ""} · text, kept as far as it was sent`);
    else addTag(el, `${response.status}${reason ? ` (${reason})` : ""} after ${metrics.played_ms} of ${metrics.audio_ms} ms · `
      + (heard ? how : "nothing was played, so nothing is kept in the conversation") + " · struck-through text was not played");
  }
  const metric: Metric = {
    reply: reply.id,
    status: response.status,
    reason,
    origin: reply.fromSpeech ? "speech_end" : "response_start",
    first_audio_ms: since(reply.firstAudio),
    playback_started_ms: since(reply.playbackStarted),
    played_ms: metrics?.played_ms ?? 0,
    audio_ms: metrics?.audio_ms ?? 0,
    text_heard: metrics?.text_heard ?? "",
    text_generated: metrics?.text_generated ?? "",
    response,
  };
  va.metrics.push(metric);
  const row = $<HTMLTableElement>("metrics").tBodies[0]!.insertRow(0);
  const star = reply.fromSpeech ? "" : "*";
  for (const text of [reply.id, reply.voice, response.status, `${metric.first_audio_ms ?? "–"}${star}`, `${metric.playback_started_ms ?? "–"}${star}`, `${metric.played_ms} / ${metric.audio_ms}`]) {
    row.insertCell().textContent = text;
  }
  if (star) row.title = "* measured from the reply's start, not from the end of speech (a typed turn, or a reply that was asked for)";
}

declare const __VOICE_DEV_KEY__: string;
declare const __VOICE_ENCLAVE__: string;
declare const __VOICE_PROJECT__: string;

/**
 * How the page reaches the harness. The page's development server relays the
 * connection and adds its own API key to the request; it sees sealed messages
 * only. A built page connects to the enclave directly with the visitor's key.
 */
async function transport(): Promise<Pick<AssistantOptions, "url" | "serverKey" | "credential">> {
  const host = __VOICE_ENCLAVE__;
  const relay = `${location.origin.replace(/^http/, "ws")}/v1/voice/realtime`;
  if (!host) {
    $("where").textContent = "development: an unattested harness on this machine";
    return { url: relay, serverKey: sessionKey(__VOICE_DEV_KEY__) };
  }
  const { EnclaveHTTPClient } = await import("tinfoil");
  const config = import.meta.env.VITE_VOICE_CONFIG as string | undefined;
  const repo = import.meta.env.VITE_VOICE_REPO as string | undefined;
  const trust = config
    ? ({ kind: "embeddedConfig", bytes: new TextEncoder().encode(config) } as const)
    : repo
      ? ({ kind: "repoPin", repo } as const)
      : ({ kind: "projectPin", project: __VOICE_PROJECT__ } as const);
  const enclave = await EnclaveHTTPClient.create(host, trust);
  const report = await enclave.ensureVerified();
  const serverKey = sessionKey(report.verifiedFacts?.cryptoMaterialData(SESSION_KEY_ID, SESSION_KEY_FORMAT));
  $("where").textContent = trust.kind === "projectPin" ? `verified enclave ${host} (${trust.project})` : `verified enclave ${host}`;
  if (import.meta.env.DEV) return { url: relay, serverKey };
  const key = visitorKey();
  return { url: `wss://${host}/v1/voice/realtime`, serverKey, credential: () => key };
}

let typedKey: string | undefined;
/** Asks once for the visitor's own Tinfoil API key and keeps it in this page's memory. */
function visitorKey(): string | undefined {
  typedKey ??= window.prompt("Your Tinfoil API key (kept in this page's memory only)") ?? undefined;
  return typedKey;
}

async function connect() {
  setPill("conn", "pending", "opening…");
  try {
    assistant = await VoiceAssistant.create({
      ...(await transport()),
      session: settings,
      items: history,
      tools,
      onEvent,
      onActivity: showActivity,
      onSpoken: (words) => {
        va.spoken.push({ at: now(), ...words });
        const reply = replies.get(words.response_id);
        if (!reply) return;
        reply.spoken.set(words.item_id, words.text);
        showWords(reply, false);
      },
      onLevel: (rms) => ($("meter-bar").style.width = `${Math.min(100, Math.round(Math.sqrt(rms) * 180))}%`),
      echoCancellation: OWN_ECHO ? "own" : "browser",
      loudness: LOUDNESS,
      onEcho: showEcho,
      onMicrophoneEnded: () => {
        showMicrophone(false);
        banner("The microphone stopped. Check the input device and press Start again.", "warn");
      },
      onClose: closed,
    });
  } catch (error) {
    closed(error instanceof Error ? error : new Error(String(error)));
    return;
  }
  attempt = 0;
  va.state.session = "open";
  setPill("conn", "ok", "open");
  if (va.state.banner.startsWith("The session")) banner("");
  showActivity("idle");
}

function closed(error?: Error) {
  // The conversation as it was heard, for the session that follows.
  if (assistant) history = assistant.items;
  assistant = undefined;
  spoken = undefined;
  va.state.session = "closed";
  showMicrophone(false);
  replies.clear();
  $<HTMLButtonElement>("btn-stop").disabled = true;
  if (!error) return;
  const delay = RETRY_SECONDS[Math.min(attempt, RETRY_SECONDS.length - 1)]!;
  attempt++;
  setPill("conn", "bad", `closed, retry in ${delay} s`);
  setPill("asr", "pending", "unknown");
  banner(`The session ended: ${error.message}. Opening a new one${history.length ? " with the conversation so far" : ""}.`);
  log("session.closed", error.message);
  setTimeout(connect, delay * 1000);
}

function showMicrophone(live: boolean, label = live ? "live" : "off") {
  va.state.mic = label;
  setPill("mic", live ? "ok" : "idle", label);
  $("btn-mic").textContent = live ? "Stop microphone" : "Start microphone";
  $("btn-mic").classList.toggle("live", live);
  if (!live) $("meter-bar").style.width = "0";
}

function microphoneProblem(error: unknown) {
  const name = error instanceof Error ? error.name : "";
  const text = !window.isSecureContext
    ? `The browser only gives microphone access to pages on http://localhost or https. This page is ${location.origin}.`
    : name === "NotAllowedError" || name === "SecurityError"
      ? "Microphone permission was denied. Allow the microphone in the site settings, then press Start again."
      : name === "NotFoundError" || name === "OverconstrainedError"
        ? "No microphone was found. Connect one and press Start again."
        : name === "NotReadableError" || name === "AbortError"
          ? "The microphone could not be opened; another application may be using it."
          : `Microphone start failed: ${error instanceof Error ? error.message : String(error)}`;
  setPill("mic", "bad", "unavailable", text);
  banner(text, "warn");
}

async function toggleMicrophone() {
  if (!assistant) return;
  if (assistant.microphone) {
    assistant.stopMicrophone();
    showMicrophone(false);
    return;
  }
  setPill("mic", "pending", "asking for permission…");
  try {
    await assistant.unlockAudio();
    await assistant.startMicrophone(OWN_ECHO ? undefined : { echoCancellation: $<HTMLInputElement>("chk-aec").checked });
    showMicrophone(true);
    if (va.state.banner.includes("icrophone")) banner("");
  } catch (error) {
    microphoneProblem(error);
  }
}

function showEcho(readings: EchoReadings) {
  va.echo = readings;
  const learned = readings.learned ? `learned after ${readings.learnedAfterMs} ms of the assistant's voice` : "not learned yet";
  $("echo-readings").textContent =
    `echo: ${learned}; the filter removes ${readings.removedDb.toFixed(0)} dB; strongest ${readings.delayMs.toFixed(0)} ms after it is played; ` +
    `opened for a talker ${readings.opened} times`;
}

/** Plays a recording into the capture path, as if it were the microphone. */
async function replay(recording: ArrayBuffer): Promise<number> {
  if (!assistant) throw new Error("no session");
  await assistant.unlockAudio();
  const input = await assistant.captureInput();
  const buffer = await input.context.decodeAudioData(recording.slice(0));
  if (!assistant.microphone) {
    assistant.listen(true);
    showMicrophone(false, "replaying a recording");
  }
  const source = input.context.createBufferSource();
  source.buffer = buffer;
  source.connect(input);
  source.start(input.context.currentTime + 0.05);
  log("replay.start", `${buffer.duration.toFixed(2)} s`);
  return new Promise((resolve) => {
    source.onended = () => {
      source.disconnect();
      log("replay.end");
      resolve(buffer.duration);
    };
  });
}

/** Asks for a setting; the controls follow what the harness answers. */
function choose(update: SessionUpdate) {
  assistant?.update(update);
}
const picked = (event: Event) => (event.target as HTMLInputElement | HTMLSelectElement).value;

$<HTMLSelectElement>("sel-tts").replaceChildren(...Object.keys(VOICES).map((model) => new Option(model, model)));
$<HTMLSelectElement>("sel-think").replaceChildren(...THINKING.map((effort) => new Option(effort === "none" ? "off" : effort, effort)));
$("btn-mic").onclick = toggleMicrophone;
$("btn-stop").onclick = () => void assistant?.stop();
$("btn-reset").onclick = async () => {
  history = [];
  turnBubbles.clear();
  partials.clear();
  forgetSpeakers();
  $("conversation").replaceChildren();
  bubble("note", "new conversation");
  const previous = assistant;
  assistant = undefined;
  spoken = undefined;
  await previous?.close();
  await connect();
};
$<HTMLSelectElement>("sel-model").onchange = (event) => {
  const session = assistant?.session;
  if (!session) return;
  const model = picked(event) || window.prompt("Name of a chat model of the inference router")?.trim();
  if (!model) {
    showSettings(session);
    return;
  }
  // Thinking follows the model's least unless it was set higher by hand.
  const least = session.reasoning.effort === leastThinking(session.model);
  choose(least ? { model, reasoning: { effort: leastThinking(model) } } : { model });
};
$<HTMLSelectElement>("sel-output").onchange = (event) => choose({ output_modalities: [picked(event)] as Session["output_modalities"] });
$<HTMLSelectElement>("sel-tts").onchange = (event) => choose({ audio: { output: { model: picked(event) } } });
$<HTMLSelectElement>("sel-voice").onchange = (event) => choose({ audio: { output: { voice: picked(event) } } });
$<HTMLInputElement>("rng-speed").oninput = (event) => ($("speed-value").textContent = `${Number(picked(event)).toFixed(2)}×`);
$<HTMLInputElement>("rng-speed").onchange = (event) => choose({ audio: { output: { speed: Number(picked(event)) } } });
$<HTMLSelectElement>("sel-think").onchange = (event) => choose({ reasoning: { effort: picked(event) } });
$<HTMLSelectElement>("sel-turns").onchange = (event) => choose({ audio: { input: { turn_detection: turnDetection(picked(event)) } } });
$<HTMLSelectElement>("sel-respond").onchange = (event) => choose({ respond: picked(event) as Session["respond"] });
$<HTMLSelectElement>("sel-interruptions").onchange = (event) => choose({ interruptions: picked(event) as Session["interruptions"] });
$<HTMLInputElement>("inp-name").onchange = (event) => choose({ assistant_name: picked(event).trim() });
$<HTMLInputElement>("chk-speakers").onchange = (event) => choose({ audio: { input: { diarization: (event.target as HTMLInputElement).checked ? {} : null } } });
$<HTMLInputElement>("chk-own-aec").checked = OWN_ECHO;
$("lbl-aec").hidden = OWN_ECHO;
$<HTMLInputElement>("chk-own-aec").onchange = (event) => {
  const url = new URL(location.href);
  if ((event.target as HTMLInputElement).checked) url.searchParams.set(ECHO_PARAMETER, "own");
  else url.searchParams.delete(ECHO_PARAMETER);
  location.assign(url);
};
$<HTMLInputElement>("chk-group").onchange = (event) => {
  const on = (event.target as HTMLInputElement).checked;
  choose({ audio: { input: { diarization: on ? {} : null } }, respond: on ? "when_addressed" : "always" });
};
$("btn-respond").onclick = () => assistant?.respond();
$("btn-end-turn").onclick = () => assistant?.endTurn();
$<HTMLFormElement>("form-text").onsubmit = async (event) => {
  event.preventDefault();
  const input = $<HTMLInputElement>("inp-text");
  const text = input.value.trim();
  if (!text) return;
  if (!assistant) {
    banner("No session is open; the message was not sent.", "warn");
    return;
  }
  await assistant.unlockAudio();
  bubble("user", text);
  assistant.sendText(text, $<HTMLInputElement>("chk-typed-text").checked ? { output_modalities: ["text"] } : undefined);
  input.value = "";
};
$<HTMLInputElement>("inp-wav").onchange = async (event) => {
  const file = (event.target as HTMLInputElement).files?.[0];
  if (file) replay(await file.arrayBuffer()).catch((error) => banner(`Could not replay ${file.name}: ${error instanceof Error ? error.message : error}`, "warn"));
};
document.addEventListener("click", () => void assistant?.unlockAudio());

if (!window.isSecureContext) {
  banner(`This page is not a secure context (${location.origin}), so the browser will refuse the microphone.`, "warn");
}
void connect();
