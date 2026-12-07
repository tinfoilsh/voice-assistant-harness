import { OUTPUT_SAMPLE_RATE, SESSION_KEY_FORMAT, SESSION_KEY_ID, sessionKey, VoiceAssistant, type Activity, type AssistantOptions, type Config, type ConfigUpdate, type EndpointEvent, type Message, type ServerEvent, type Summary, type Tool } from "tinfoil-voice";

const VOICES: Record<string, string[]> = {
  "qwen3-tts": ["serena", "vivian", "aiden", "dylan", "eric", "ryan", "ono_anna", "sohee", "uncle_fu"],
  "voxtral-tts": ["neutral_female", "neutral_male", "casual_female", "casual_male", "cheerful_female"],
};
const THINKING = ["none", "low", "high", "xhigh", "max"];
const RETRY_SECONDS = [1, 2, 4, 8];

const $ = <T extends HTMLElement = HTMLElement>(id: string) => document.getElementById(id) as T;
const now = () => performance.now();

interface ReplyView {
  id: string;
  origin: number;
  fromSpeech: boolean;
  firstAudio?: number;
  playbackStarted?: number;
  generated: string;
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
  done: Summary;
}

const notes: string[] = [];
const tools: Tool[] = [
  {
    definition: {
      type: "function",
      function: {
        name: "get_time",
        description: "Returns the current date and time in an IANA time zone.",
        parameters: { type: "object", properties: { timezone: { type: "string", description: "For example Asia/Tokyo" } }, required: ["timezone"] },
      },
    },
    run: ({ timezone }) => ({
      timezone,
      now: new Intl.DateTimeFormat("en-US", { dateStyle: "full", timeStyle: "short", timeZone: String(timezone) }).format(new Date()),
    }),
  },
  {
    definition: {
      type: "function",
      function: {
        name: "save_note",
        description: "Saves a short note for the user. Notes stay in this page.",
        parameters: { type: "object", properties: { text: { type: "string" } }, required: ["text"] },
      },
    },
    run: ({ text }) => {
      notes.push(String(text));
      return { saved: true, count: notes.length };
    },
  },
  {
    definition: { type: "function", function: { name: "list_notes", description: "Lists the user's saved notes.", parameters: { type: "object", properties: {} } } },
    run: () => ({ notes }),
  },
];

let assistant: VoiceAssistant | undefined;
let settings: ConfigUpdate = {};
let history: Message[] = [];
let attempt = 0;
/** When the speech of the turn that ended last stopped, as this page detected it. */
let lastSpeechEnd = 0;
let partialBubble: HTMLElement | undefined;
/** The bubble of each spoken turn, to mark what the gate decided about it. */
const turnBubbles = new Map<number, HTMLElement>();
/** The turns each speaker took part in, by the speaker's number. */
const speakerTurns = new Map<number, number>();
/** The diarizer is being connected: its next connection numbers the speakers anew. */
let diarizerConnecting = false;
const replies = new Map<string, ReplyView>();
const va = {
  events: [] as (ServerEvent & { at: number })[],
  metrics: [] as Metric[],
  state: { session: "starting", recognizer: "unknown", mic: "off", activity: "idle" as Activity, banner: "" },
  assistant: () => assistant,
  replay,
};
Object.assign(window, { va });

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

function showSettings(config: Config) {
  $<HTMLSelectElement>("sel-tts").value = config.speech_model;
  const voices = $<HTMLSelectElement>("sel-voice");
  voices.replaceChildren(...(VOICES[config.speech_model] ?? [config.voice]).map((voice) => new Option(voice, voice)));
  voices.value = config.voice;
  $<HTMLInputElement>("rng-speed").value = String(config.speed);
  $("speed-value").textContent = `${config.speed.toFixed(2)}×`;
  $<HTMLSelectElement>("sel-think").value = config.reasoning_effort;
  $<HTMLInputElement>("chk-gate").checked = config.gate;
  $<HTMLInputElement>("inp-name").value = config.name;
  $<HTMLInputElement>("num-gate").value = String(config.gate_threshold);
  $<HTMLInputElement>("num-context").value = String(config.gate_context);
  // A service from before the setting does not report it.
  $("lbl-diarize").hidden = $("lbl-group").hidden = config.diarize === undefined;
  $<HTMLInputElement>("chk-diarize").checked = Boolean(config.diarize);
  $<HTMLInputElement>("chk-group").checked = config.gate && Boolean(config.diarize);
  settings = {
    speech_model: config.speech_model, voice: config.voice, speed: config.speed, reasoning_effort: config.reasoning_effort,
    gate: config.gate, name: config.name, gate_threshold: config.gate_threshold, gate_context: config.gate_context,
    diarize: config.diarize,
  };
}

/** "Speaker 2", or "Speakers 2 and 1" when several people spoke in one turn. */
function speakerNames(speakers: number[]) {
  if (speakers.length === 1) return `Speaker ${speakers[0]}`;
  return `Speakers ${speakers.slice(0, -1).join(", ")} and ${speakers.at(-1)}`;
}

function speakerChip(speaker: number, text: string) {
  const chip = document.createElement("span");
  chip.className = "who";
  chip.style.setProperty("--speaker", String(speaker));
  chip.textContent = text;
  return chip;
}

/** Lists the speakers heard so far, each with the turns it took part in. */
function showSpeakers() {
  const heard = [...speakerTurns].sort(([one], [other]) => one - other);
  $("speakers").hidden = heard.length === 0;
  $("speakers").replaceChildren("Heard so far:", ...heard.map(([speaker, turns]) =>
    speakerChip(speaker, `Speaker ${speaker} · ${turns} ${turns === 1 ? "turn" : "turns"}`)));
}

function forgetSpeakers() {
  speakerTurns.clear();
  showSpeakers();
}

function verdict(probability?: number) {
  return probability === undefined ? "" : ` (probability ${probability.toFixed(2)})`;
}

function onEvent(event: ServerEvent) {
  const at = now();
  va.events.push({ at, ...event });
  if (va.events.length > 5000) va.events.splice(0, 1000);
  if (!["audio", "response.text", "response.reasoning", "transcript.partial", "history"].includes(event.type)) {
    const { type, ...rest } = event as ServerEvent & { session?: string; config?: unknown; done?: unknown };
    delete rest.session;
    delete rest.config;
    delete rest.done;
    log(type, JSON.stringify(rest).slice(0, 300));
  }
  switch (event.type) {
    case "session.ready":
    case "session.updated":
      showSettings(event.config);
      break;
    case "recognizer": {
      const shown = { ready: ["ok", "ready"], connecting: ["pending", "connecting…"], error: ["bad", "reconnecting"] }[event.state];
      va.state.recognizer = event.state;
      setPill("asr", shown[0]!, shown[1]!, event.message);
      if (event.state === "error") banner(`Speech recognition is unavailable: ${event.message ?? ""}`, "warn");
      else if (event.state === "ready" && va.state.banner.startsWith("Speech recognition")) banner("");
      break;
    }
    case "diarizer":
      if (event.state === "error") banner(`Speaker labels are unavailable: ${event.message ?? ""}`, "warn");
      else if (event.state === "ready" && va.state.banner.startsWith("Speaker labels")) banner("");
      if (event.state === "ready" && diarizerConnecting && speakerTurns.size) {
        bubble("note", "the speaker labels were connected again: the numbers start over");
        forgetSpeakers();
      }
      diarizerConnecting = event.state === "connecting";
      break;
    case "transcript.partial":
      partialBubble ??= bubble("user partial", "");
      partialBubble.textContent = event.text || "…";
      break;
    case "turn.dropped":
      partialBubble?.remove();
      partialBubble = undefined;
      break;
    case "transcript.final": {
      const el = partialBubble ?? bubble("user", "");
      el.className = "msg user";
      el.textContent = event.text;
      if (event.speakers?.length) {
        el.prepend(speakerChip(event.speakers[0]!, speakerNames(event.speakers)));
        for (const speaker of event.speakers) speakerTurns.set(speaker, (speakerTurns.get(speaker) ?? 0) + 1);
        showSpeakers();
      }
      partialBubble = undefined;
      if (event.turn) turnBubbles.set(event.turn, el);
      break;
    }
    case "turn.passed": {
      const el = turnBubbles.get(event.turn);
      if (!el) break;
      el.classList.add("passed");
      addTag(el, `heard, not answered: ${event.reason}${verdict(event.probability)}`);
      break;
    }
    case "response.start": {
      const fromSpeech = Boolean(event.turn) && lastSpeechEnd > 0;
      const asked = event.turn ? turnBubbles.get(event.turn) : undefined;
      if (asked && event.config.gate) addTag(asked, `answered${verdict(event.probability)}${event.reason ? `: ${event.reason}` : ""}`);
      replies.set(event.response, {
        id: event.response,
        origin: fromSpeech ? lastSpeechEnd : at,
        fromSpeech,
        generated: "",
        thinking: "",
        bubble: bubble("assistant", ""),
      });
      $<HTMLButtonElement>("btn-stop").disabled = false;
      break;
    }
    case "response.text": {
      const reply = replies.get(event.response);
      if (!reply) break;
      reply.generated += event.delta;
      reply.bubble.textContent = reply.generated;
      break;
    }
    case "response.reasoning": {
      const reply = replies.get(event.response);
      if (!reply) break;
      reply.thinkBubble ??= bubble("thinking", "", reply.bubble);
      reply.thinking += event.delta;
      reply.thinkBubble.textContent = `thinking: ${reply.thinking}`;
      break;
    }
    case "tool.call": {
      const reply = replies.get(event.response);
      bubble("tool", `tool ${event.call.function.name}(${event.call.function.arguments})`, reply?.bubble);
      break;
    }
    case "audio": {
      const reply = replies.get(event.response);
      if (reply && reply.firstAudio === undefined) reply.firstAudio = at;
      break;
    }
    case "response.done": {
      const reply = replies.get(event.response);
      if (!reply) break;
      finish(reply, event.done);
      replies.delete(event.response);
      if (replies.size === 0) $<HTMLButtonElement>("btn-stop").disabled = true;
      break;
    }
    case "history":
      history = event.messages ?? [];
      break;
    case "notice":
      bubble("note", event.message);
      break;
    case "error":
      bubble("note", `${event.scope}: ${event.message}`);
      if (event.scope !== "protocol") banner(`${event.scope}: ${event.message}`, "warn");
      break;
  }
}

/** What the event log says about a decision of turn detection. */
function endpointNote(event: EndpointEvent): string {
  switch (event.kind) {
    case "turn_check":
      return `the turn sounds complete with probability ${event.probability?.toFixed(2)}, answered in ${Math.round(event.inferenceMs ?? 0)} ms`;
    case "turn_held":
      return "held open: the turn did not sound complete";
    case "turn_end":
      return `after ${Math.round(event.silenceMs)} ms of silence`;
    default:
      return "";
  }
}

function finish(reply: ReplyView, done: Summary) {
  const ms = (samples: number) => Math.round((samples * 1000) / OUTPUT_SAMPLE_RATE);
  const since = (value?: number) => (value === undefined ? null : Math.round(value - reply.origin));
  const el = reply.bubble;
  if (done.status === "completed" && done.heard_all) {
    el.textContent = done.text_generated;
  } else {
    const heard = done.text_heard.replace(/\.\.\.$/, "");
    el.textContent = heard ? `${heard}… ` : "";
    const rest = done.text_generated.startsWith(heard) ? done.text_generated.slice(heard.length) : done.text_generated;
    if (rest.trim()) {
      const cut = document.createElement("span");
      cut.className = "unheard";
      cut.textContent = rest.trim();
      el.append(cut);
    }
    const how = done.heard_text_is_estimate ? "heard part estimated from playback time" : "heard part from completed sentences";
    addTag(el, `${done.status} (${done.reason}) after ${ms(done.played_samples)} of ${ms(done.audio_samples)} ms · `
      + (heard ? how : "nothing was played, so nothing is kept in the conversation") + " · struck-through text was not played");
  }
  const metric: Metric = {
    reply: reply.id,
    status: done.status,
    reason: done.reason,
    origin: reply.fromSpeech ? "speech_end" : "response_start",
    first_audio_ms: since(reply.firstAudio),
    playback_started_ms: since(reply.playbackStarted),
    played_ms: ms(done.played_samples),
    audio_ms: ms(done.audio_samples),
    text_heard: done.text_heard,
    text_generated: done.text_generated,
    done,
  };
  va.metrics.push(metric);
  const row = $<HTMLTableElement>("metrics").tBodies[0]!.insertRow(0);
  const star = reply.fromSpeech ? "" : "*";
  const voice = done.config.speech_model.replace("-tts", "") + (done.config.speed === 1 ? "" : ` ×${done.config.speed}`);
  for (const text of [reply.id, voice, done.status, `${metric.first_audio_ms ?? "–"}${star}`, `${metric.playback_started_ms ?? "–"}${star}`, `${metric.played_ms} / ${metric.audio_ms}`]) {
    row.insertCell().textContent = text;
  }
  if (star) row.title = "* measured from the reply's start, not from the end of speech (typed turn)";
}

declare const __VOICE_DEV_KEY__: string;

/**
 * How the page reaches the harness. The page's development server relays the
 * connection and adds its own API key to the request; it sees sealed messages
 * only. A built page connects to the enclave directly with the visitor's key.
 */
async function transport(): Promise<Pick<AssistantOptions, "url" | "serverKey" | "credential">> {
  const host = import.meta.env.VITE_VOICE_ENCLAVE as string | undefined;
  const relay = `${location.origin.replace(/^http/, "ws")}/v1/voice/realtime`;
  if (!host) {
    $("where").textContent = "development: an unattested harness on this machine";
    return { url: relay, serverKey: sessionKey(__VOICE_DEV_KEY__) };
  }
  const { EnclaveHTTPClient } = await import("tinfoil");
  const config = import.meta.env.VITE_VOICE_CONFIG as string | undefined;
  const trust = config
    ? ({ kind: "embeddedConfig", bytes: new TextEncoder().encode(config) } as const)
    : ({ kind: "repoPin", repo: import.meta.env.VITE_VOICE_REPO as string } as const);
  const enclave = await EnclaveHTTPClient.create(host, trust);
  const report = await enclave.ensureVerified();
  const serverKey = sessionKey(report.verifiedFacts?.cryptoMaterialData(SESSION_KEY_ID, SESSION_KEY_FORMAT));
  $("where").textContent = `verified enclave ${host}`;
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
      session: { ...settings, ...(history.length ? { messages: history } : {}) },
      tools,
      detector: { modelURL: "/silero_vad.onnx", wasmURL: "/ort-wasm-simd-threaded.wasm" },
      turnDetector: { modelURL: "/smart-turn-v3.2-cpu.onnx", wasmURL: "/ort-wasm-simd-threaded.wasm" },
      bargeIn: $<HTMLSelectElement>("sel-barge").value as "speech" | "off",
      onEvent,
      onActivity: showActivity,
      onEndpoint: (event) => {
        if (event.kind === "turn_end") lastSpeechEnd = now() - event.silenceMs;
        log(`endpoint.${event.kind}`, endpointNote(event));
      },
      onLevel: (rms) => ($("meter-bar").style.width = `${Math.min(100, Math.round(Math.sqrt(rms) * 180))}%`),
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
  assistant.setTurnHold($<HTMLInputElement>("chk-turn").checked);
  attempt = 0;
  va.state.session = "open";
  setPill("conn", "ok", "open");
  if (va.state.banner.startsWith("The session")) banner("");
  showActivity("idle");
}

function closed(error?: Error) {
  assistant = undefined;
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
    await assistant.startMicrophone({ echoCancellation: $<HTMLInputElement>("chk-aec").checked });
    showMicrophone(true);
    if (va.state.banner.includes("icrophone")) banner("");
  } catch (error) {
    microphoneProblem(error);
  }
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

function choose(update: ConfigUpdate) {
  settings = { ...settings, ...update };
  assistant?.update(update);
}

$<HTMLSelectElement>("sel-tts").replaceChildren(...Object.keys(VOICES).map((model) => new Option(model, model)));
$<HTMLSelectElement>("sel-think").replaceChildren(...THINKING.map((effort) => new Option(effort === "none" ? "off" : effort, effort)));
$("btn-mic").onclick = toggleMicrophone;
$("btn-stop").onclick = () => void assistant?.stop();
$("btn-reset").onclick = async () => {
  history = [];
  turnBubbles.clear();
  forgetSpeakers();
  $("conversation").replaceChildren();
  bubble("note", "new conversation");
  const previous = assistant;
  assistant = undefined;
  await previous?.close();
  await connect();
};
$<HTMLSelectElement>("sel-tts").onchange = (event) => choose({ speech_model: (event.target as HTMLSelectElement).value });
$<HTMLSelectElement>("sel-voice").onchange = (event) => choose({ voice: (event.target as HTMLSelectElement).value });
$<HTMLInputElement>("rng-speed").oninput = (event) => ($("speed-value").textContent = `${Number((event.target as HTMLInputElement).value).toFixed(2)}×`);
$<HTMLInputElement>("rng-speed").onchange = (event) => choose({ speed: Number((event.target as HTMLInputElement).value) });
$<HTMLSelectElement>("sel-think").onchange = (event) => choose({ reasoning_effort: (event.target as HTMLSelectElement).value });
$<HTMLInputElement>("chk-gate").onchange = (event) => choose({ gate: (event.target as HTMLInputElement).checked });
$<HTMLInputElement>("inp-name").onchange = (event) => choose({ name: (event.target as HTMLInputElement).value.trim() });
$<HTMLInputElement>("num-gate").onchange = (event) => choose({ gate_threshold: Number((event.target as HTMLInputElement).value) });
$<HTMLInputElement>("chk-diarize").onchange = (event) => choose({ diarize: (event.target as HTMLInputElement).checked });
$<HTMLInputElement>("chk-group").onchange = (event) => {
  const on = (event.target as HTMLInputElement).checked;
  choose({ gate: on, diarize: on });
};
$<HTMLInputElement>("num-context").onchange = (event) => choose({ gate_context: Number((event.target as HTMLInputElement).value) });
$<HTMLSelectElement>("sel-barge").onchange = (event) => assistant?.setBargeIn((event.target as HTMLSelectElement).value as "speech" | "off");
$<HTMLInputElement>("chk-turn").onchange = (event) => assistant?.setTurnHold((event.target as HTMLInputElement).checked);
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
  assistant.sendText(text);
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
