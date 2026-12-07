# Voice Assistant Harness

The voice harness is an enclave that runs a spoken conversation for any front end. A client sends the caller's speech and plays what comes back; the harness transcribes the speech, asks the language model, splits the reply into sentences, has them spoken, and keeps the conversation as the caller actually heard it. It reaches the three model services through Tinfoil's attested inference router with the caller's own credential.

The page, the microphone, speech detection and playback stay with the client; [client](client) holds a browser library for them and a demo page. What a caller says and hears is plaintext only in the client and in enclaves. The harness logs no speech, text or credential, writes nothing to disk, and holds a conversation in memory only until its session ends.

## API

A client opens the WebSocket at `/v1/voice/realtime` with the subprotocol `tinfoil-noise-v1` and runs a Noise handshake (`Noise_NK_25519_ChaChaPoly_BLAKE2s`, prologue `tinfoil realtime session v1`) against the X25519 key that the enclave's attestation endorses under the id `voice-session`. Every later message is binary and sealed in that channel: a flag byte (`0` more, `1` last) followed by a piece of one JSON event.

The first event is `session.update` with the session's settings and a `credential`, a Tinfoil API key or access token. A later `session.update` with a `credential` replaces it, which is how a client keeps a short-lived token fresh. A site that relays the WebSocket may put the credential in the `Authorization` header of the upgrade request instead; the relay then sees that credential and nothing else of the session.

[internal/voice/protocol.go](internal/voice/protocol.go) defines the events and the session settings. Audio is mono 16-bit PCM in base64, 16 kHz from the client and 24 kHz to it. The client decides when a turn ends (`turn.end`), reports how much of a reply it has played (`playback`), and runs the tools it declares (`tool.call`, `tool.result`).

With the `gate` setting on, the session answers only the spoken turns meant for the assistant. A decision model judges each turn while the reply is already being written; the reply is held until the verdict and dropped unseen when the turn was not for the assistant (`turn.passed`). Such a turn stays in the conversation as speech the assistant heard.

With the `diarize` setting on, each spoken turn names who spoke in it, as "Speaker 1", "Speaker 2", in the order the voices were first heard: in `transcript.final` and at the start of the turn's line in the conversation. The session's audio goes to the diarization service of the small-models enclaves, whose hosts are listed in `VOICE_DIARIZER_ENCLAVES` (`-diarizers`, separated by commas). A worker verifies such an enclave against the config registry project `tinfoil-inference/small-models` before it connects, and sends the caller's credential on that verified connection only. The inference router does not relay this route yet, which is why the enclaves are named. Without the list the setting stays off.

## Isolation

The process that holds the callers' connections relays sealed messages and cannot open them. Each caller is served by a process of its own, which ends the channel, holds that caller's credential and conversation, and exits with the session. Before a worker reads anything from a caller it gives up the file system, every network destination but port 443, new processes, and the means to inspect another process ([internal/confine](internal/confine)).

## Development

```sh
GOWORK=off go test -race ./...
GOWORK=off go vet ./...
openssl genpkey -algorithm X25519 -out key.pem
GOWORK=off go run . -addr 127.0.0.1:8443 -key key.pem
```

A harness outside an enclave has no attestation: its client is given the public half of `key.pem` directly.

## Deployment

[tinfoil-config.json](tinfoil-config.json) is the measured configuration, in the canonical form that a client verifies the enclave against. A version tag builds the image, and the configuration is pinned to that image's digest. `TINFOIL_ROUTER_ENCLAVE` names the inference router, which every worker attests before it serves a caller and which is the only host the enclave may reach; `VOICE_MAX_SESSIONS` bounds the sessions served at once (64 by default).

```sh
tinfoil container create voice --config tinfoil-config.json
```

## Reporting Vulnerabilities

Please report security vulnerabilities by emailing [security@tinfoil.sh](mailto:security@tinfoil.sh).
