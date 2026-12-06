# Voice Assistant Harness

The voice harness is an enclave that runs a spoken conversation for any front end. A client sends the caller's speech and plays what comes back; the harness transcribes the speech, asks the language model, splits the reply into sentences, has them spoken, and keeps the conversation as the caller actually heard it. It reaches the three model services through Tinfoil's attested inference router with the caller's own credential.

The page, the microphone, speech detection and playback stay with the client; [client](client) holds a browser library for them and a demo page. What a caller says and hears is plaintext only in the client and in enclaves. The harness logs no speech, text or credential, writes nothing to disk, and holds a conversation in memory only until its session ends.

## API

A browser uses two sealed requests, both made with the Tinfoil SDK's verified `fetch`:

- `POST /v1/voice/sessions` with `{"session": {…settings}}` opens a session. The response is an event stream (`text/event-stream`, one JSON event per `data:` line) that stays open for as long as the session lives. Its first event, `session.ready`, carries the `session` value that names the session.
- `POST /v1/voice/events` with `{"session": "…", "seq": 1, "events": […]}` sends the client's events. `seq` counts a session's requests from 1; a request out of order is refused with HTTP 409 and the `expected` number. A session ends two minutes after its client's last request, so a quiet client sends a request without events.

A client that can pin the enclave's TLS key may use the WebSocket at `/v1/voice/realtime` instead, with one event per message in both directions.

Every request needs `Authorization: Bearer` with a Tinfoil API key or access token. A session uses the credential of its client's latest request.

[internal/voice/protocol.go](internal/voice/protocol.go) defines the events and the session settings. Audio is mono 16-bit PCM in base64, 16 kHz from the client and 24 kHz to it. The client decides when a turn ends (`turn.end`), reports how much of a reply it has played (`playback`), and runs the tools it declares (`tool.call`, `tool.result`).

## Development

```sh
GOWORK=off go test -race ./...
GOWORK=off go vet ./...
GOWORK=off go run . -addr 127.0.0.1:8443
```

A harness outside an enclave has no shim in front of it: request bodies are not sealed and credentials are checked only by the router.

## Deployment

[tinfoil-config.yml](tinfoil-config.yml) is the measured configuration. `TINFOIL_ROUTER_ENCLAVE` names the inference router, which must attest at boot; `VOICE_MAX_SESSIONS` bounds the sessions served at once (200 by default).

## Reporting Vulnerabilities

Please report security vulnerabilities by emailing [security@tinfoil.sh](mailto:security@tinfoil.sh).
