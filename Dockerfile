# syntax=docker/dockerfile:1

FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
COPY go.mod go.sum *.go /src/voice-assistant-harness/
COPY internal/ /src/voice-assistant-harness/internal/
WORKDIR /src/voice-assistant-harness
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w -buildid=' -o /voice-assistant-harness .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:1b7b9f0f0e0a1d2155f531db587cc48ec26aaf97ab64364225f5bf18a054e66a
COPY --from=build /voice-assistant-harness /voice-assistant-harness
EXPOSE 8443
ENTRYPOINT ["/voice-assistant-harness"]
