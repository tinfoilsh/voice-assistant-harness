// Package upstream reaches the model services a conversation uses: the
// realtime recognizer, the language model, the voice and the diarizer. Every
// request goes to an attested enclave with the caller's own credential: the
// inference router, or for the diarizer the enclaves that serve it.
package upstream

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	tinfoil "github.com/tinfoilsh/tinfoil-go"

	"github.com/tinfoilsh/voice-assistant-harness/internal/voice"
)

const (
	// routerRepo is the source repository the inference router is verified
	// against.
	routerRepo = "tinfoilsh/confidential-model-router"
	// diarizerProject is the config registry project the enclaves of the
	// diarization service are verified against.
	diarizerProject = "tinfoil-inference/small-models"
	// errorDetailBytes bounds how much of a service's refusal is passed on.
	errorDetailBytes = 300
)

// Service is the inference router.
type Service struct {
	base   string
	client *http.Client
	// diarizers are the enclaves of the diarization service. A session's
	// first connection goes to one of them, so that sessions spread over
	// them, and each further one goes to the one after.
	diarizers []*diarizerEnclave
	// first picks, among so many enclaves, the one of a session's first
	// connection.
	first func(enclaves int) int
}

// diarizerEnclave is one address of the diarization service.
type diarizerEnclave struct {
	base string
	// host is the enclave to verify. It is empty for a service that is
	// reached without attestation, which never gets a credential.
	host string

	mu sync.Mutex
	// client is pinned to the key the enclave attested, once it has.
	client *http.Client
}

// Attest verifies the router enclave at host and returns a service whose
// connections are pinned to the key it attested.
func Attest(ctx context.Context, host string) (*Service, error) {
	verified, err := tinfoil.NewEnclaveHTTPClient(ctx, host, tinfoil.RepoPin{Repo: routerRepo}, &tinfoil.EnclaveOptions{Transport: tinfoil.TLS{}})
	if err != nil {
		return nil, err
	}
	return &Service{base: "https://" + host, client: verified.Client, first: rand.IntN}, nil
}

// Unverified reaches a router at base without attestation, for tests and
// local development. Its sessions start at the first diarizer.
func Unverified(base string, client *http.Client) *Service {
	return &Service{base: strings.TrimRight(base, "/"), client: client, first: func(int) int { return 0 }}
}

// WithDiarizers adds the diarization service at hosts, enclaves that serve it.
// Each is verified when a session first connects to it, and gets the session's
// audio with the caller's credential.
func (s *Service) WithDiarizers(hosts ...string) *Service {
	for _, host := range hosts {
		s.diarizers = append(s.diarizers, &diarizerEnclave{base: "https://" + host, host: host})
	}
	return s
}

// WithUnverifiedDiarizer adds a diarization service at base that is reached
// without attestation and without the caller's credential, for tests and
// local development.
func (s *Service) WithUnverifiedDiarizer(base string) *Service {
	s.diarizers = append(s.diarizers, &diarizerEnclave{base: strings.TrimRight(base, "/")})
	return s
}

// verified returns the client that reaches the enclave, verifying it first
// when it has not been. The client verifies again by itself when the enclave's
// key changes.
func (e *diarizerEnclave) verified(ctx context.Context) (*http.Client, error) {
	if e.host == "" {
		return http.DefaultClient, nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client == nil {
		verified, err := tinfoil.NewEnclaveHTTPClient(ctx, e.host, tinfoil.ProjectPin{Project: diarizerProject}, &tinfoil.EnclaveOptions{Transport: tinfoil.TLS{}})
		if err != nil {
			return nil, err
		}
		e.client = verified.Client
	}
	return e.client, nil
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
