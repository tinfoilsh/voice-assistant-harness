// Package upstream reaches the model services a conversation uses: the
// realtime recognizer, the language model and the voice. Every request goes
// to the attested inference router with the caller's own credential.
package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	tinfoil "github.com/tinfoilsh/tinfoil-go"

	"github.com/tinfoilsh/voice-assistant-harness/internal/voice"
)

const (
	// routerRepo is the source repository the inference router is verified
	// against.
	routerRepo = "tinfoilsh/confidential-model-router"
	// errorDetailBytes bounds how much of a service's refusal is passed on.
	errorDetailBytes = 300
)

// Service is the inference router.
type Service struct {
	base   string
	client *http.Client
	// diarizer, when set, is the base URL of the diarization service.
	diarizer string
}

// Attest verifies the router enclave at host and returns a service whose
// connections are pinned to the key it attested.
func Attest(ctx context.Context, host string) (*Service, error) {
	verified, err := tinfoil.NewEnclaveHTTPClient(ctx, host, tinfoil.RepoPin{Repo: routerRepo}, &tinfoil.EnclaveOptions{Transport: tinfoil.TLS{}})
	if err != nil {
		return nil, err
	}
	return &Service{base: "https://" + host, client: verified.Client}, nil
}

// Unverified reaches a router at base without attestation, for tests and
// local development.
func Unverified(base string, client *http.Client) *Service {
	return &Service{base: strings.TrimRight(base, "/"), client: client}
}

// WithDiarizer adds the diarization service at base. It is reached without
// attestation, and receives a session's audio and nothing of its caller.
func (s *Service) WithDiarizer(base string) *Service {
	s.diarizer = strings.TrimRight(base, "/")
	return s
}

// For returns the model services as one caller uses them. credential gives
// the caller's current Authorization header, which is sent with every request
// and kept nowhere else. refused is called when a service turns it down.
func (s *Service) For(credential func() string, refused func()) voice.Upstream {
	return &caller{service: s, credential: credential, refused: refused}
}

type caller struct {
	service    *Service
	credential func() string
	refused    func()
}

// answered notes the status of a service's answer.
func (c *caller) answered(response *http.Response) {
	if response.StatusCode == http.StatusUnauthorized {
		c.refused()
	}
}

func (c *caller) post(ctx context.Context, path string, body io.Reader) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.service.base+path, body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", c.credential())
	response, err := c.service.client.Do(request)
	if err == nil {
		c.answered(response)
	}
	return response, err
}

// refusal describes a response that is not the stream that was asked for.
func refusal(service string, response *http.Response) error {
	detail, _ := io.ReadAll(io.LimitReader(response.Body, errorDetailBytes))
	return fmt.Errorf("%s returned HTTP %d: %s", service, response.StatusCode, strings.TrimSpace(string(detail)))
}

// idle cancels a request whose stream stays silent for too long.
type idle struct {
	timer  *time.Timer
	within time.Duration
}

func watchIdle(ctx context.Context, within time.Duration) (context.Context, *idle, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	watch := &idle{timer: time.AfterFunc(within, cancel), within: within}
	return ctx, watch, func() {
		watch.timer.Stop()
		cancel()
	}
}

func (i *idle) touch() { i.timer.Reset(i.within) }
