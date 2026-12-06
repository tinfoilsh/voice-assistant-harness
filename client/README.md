# Tinfoil Voice

Tinfoil Voice is the browser client for the [voice assistant harness](..). It gives a web page a spoken conversation with a model: it captures the microphone, detects speech and the end of a turn in the page, sends the caller's speech to the harness, plays the reply as it arrives, and stops it when the caller talks over it. What the caller says and hears is plaintext only in the page and in enclaves.

```ts
import { EnclaveHTTPClient } from "tinfoil";
import { VoiceAssistant } from "tinfoil-voice";

const enclave = await EnclaveHTTPClient.create("voice.example.com", { kind: "repoPin", repo: "owner/name" });

const assistant = await VoiceAssistant.create({
  baseURL: enclave.baseURL,
  fetch: enclave.fetch,
  credential: () => accessToken,
  session: { instructions: "You are a tutor.", speed: 1.1 },
  tools: [{ definition: { type: "function", function: { name: "open_lesson", parameters: { type: "object", properties: {} } } }, run: () => openLesson() }],
  detector: { modelURL: "/silero_vad.onnx", wasmURL: "/ort-wasm-simd-threaded.wasm" },
  turnDetector: { modelURL: "/smart-turn-v3.2-cpu.onnx", wasmURL: "/ort-wasm-simd-threaded.wasm" },
  onEvent: (event) => render(event),
  onActivity: (activity) => show(activity),
  onClose: (error) => reconnect(error),
});
await assistant.startMicrophone();
```

Create the assistant from a click, so that the browser lets the page play audio. `credential` returns the caller's Tinfoil API key or access token and is read for every request; leave it out when a relay of yours adds the key. Tools run in the page. `assistant.history` holds the conversation as the caller heard it; pass it as `session.messages` to continue it in a new session.

A turn ends after 640 ms of silence. `turnDetector` is optional: with it, a turn that does not sound complete to an end-of-turn model stays open until more speech or 1.5 s of silence, and `assistant.setTurnHold(false)` switches that off. The model is asked 256 ms before the turn would end and runs on the page's main thread, for about 0.1 s on a fast desktop processor; a turn's end waits for an answer that takes longer.

The page serves `ort-wasm-simd-threaded.wasm` from `onnxruntime-web` itself, and the models in `assets` of this package:

| File | Model | Source | SHA-256 | License |
|---|---|---|---|---|
| `silero_vad.onnx` | Silero VAD v6.3 | `src/silero_vad/data/silero_vad.onnx` of [snakers4/silero-vad](https://github.com/snakers4/silero-vad/tree/63d4a2a7bfce8cd9bb39ed8fa0afcb5236d73e01) at tag `v6.3`, the file of the `silero-vad` 6.3 package | `f6f4407b41e05e277e7f5cfd9b9ae957b1dfe763c6076a934734c0b448e09b31` | MIT |
| `smart-turn-v3.2-cpu.onnx` | Smart Turn v3.2 with 8-bit weights | [pipecat-ai/smart-turn-v3](https://huggingface.co/pipecat-ai/smart-turn-v3/tree/f766f81d3cfdf7737ac64aad813d91bbfd56bf93) at revision `f766f81d3cfdf7737ac64aad813d91bbfd56bf93` | `2bb026316b14a660486a75b1733cd3fbab8c2fd0314dc9af7be49f8cca967e4f` | BSD-2-Clause |

`VoiceConnection`, `Capture`, `Player`, `SpeechDetector`, `TurnDetector` and `Endpointer` are exported for a page that wants only some of the parts.

## Development

```sh
npm install
npm test
npm run typecheck
TINFOIL_API_KEY=... VOICE_HARNESS_URL=http://127.0.0.1:8443 npm run dev
```

`npm run dev` serves the demo in [demo](demo) and relays its requests to a harness running on the same machine, adding the API key so that the page never holds it. Set `VITE_VOICE_ENCLAVE` and `VITE_VOICE_REPO` to build the demo for a deployed harness instead, which it then verifies before use.

## Reporting Vulnerabilities

Please report security vulnerabilities by emailing [security@tinfoil.sh](mailto:security@tinfoil.sh).
