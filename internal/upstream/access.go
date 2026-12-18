package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
)

// A caller's credential need not be one the model services take. An enclave
// that runs the harness beside a service of its own can have that service
// trade it: the caller's credential goes to the enclave's services, and the
// model services are shown what it was traded for, for as long as the trade
// lasts.

const (
	// accessLimit bounds a trade, and maxAccessBytes its answer.
	accessLimit    = 10 * time.Second
	maxAccessBytes = 64 << 10
	// maxAccessHeaders bounds the headers a trade adds to a request, and
	// accessHeaderPrefix starts their names: headers of the enclave's own,
	// none that HTTP gives a meaning to.
	maxAccessHeaders   = 16
	accessHeaderPrefix = "X-"
	// maxAccessSeconds bounds how long a trade may say it lasts.
	maxAccessSeconds = 3600
	// renewShare is the part of a trade's life after which it is made again.
	renewShare = 2
	// freshAccess is how soon after a trade a model service's refusal is the
	// credential's own, and not that of a trade that has aged.
	freshAccess = 10 * time.Second
	// accessRetry is how long after a trade that could not be made a session
	// with no request to send tries the next one.
	accessRetry = 5 * time.Second
)

var (
	errAccessRefused = errors.New("the enclave's credential service refused the credential")
	errAccessAnswer  = errors.New("the enclave's credential service gave an answer that cannot be used")
)

// accessAnswer is what a credential service answers a trade with: the
// Authorization header and the other headers the model services are shown,
// and the seconds they are good for.
type accessAnswer struct {
	Authorization string            `json:"authorization"`
	Headers       map[string]string `json:"headers"`
	ExpiresIn     int               `json:"expires_in"`
}

// access is what the model services are shown for a caller's credential.
type access struct {
	headers http.Header
	// of is the caller's credential the headers were traded for.
	of string
	// made is when they were traded, renew when they are traded again, and
	// expires when they are good no more.
	made, renew, expires time.Time
}

// WithAccess returns the service with each caller's credential traded at
// address for what the model services are shown. The service there belongs to
// the same enclave as the harness, whose measured configuration names it,
// and is reached without an attestation of its own.
func (s *Service) WithAccess(address string) *Service {
	with := *s
	with.access, with.beside = address, unredirected(&http.Client{})
	return &with
}

// shown returns the headers that authorize the caller with the model
// services: its own credential, or what the enclave's service trades it for.
func (c *caller) shown(ctx context.Context) (http.Header, error) {
	own := c.credential()
	if c.service.access == "" {
		return http.Header{"Authorization": {own}}, nil
	}
	c.trading.Lock()
	defer c.trading.Unlock()
	held := c.traded
	if held != nil && held.of != own {
		held = nil
	}
	if held != nil && time.Now().Before(held.renew) {
		return held.headers.Clone(), nil
	}
	traded, err := c.trade(ctx, own)
	switch {
	case err == nil:
		c.traded = traded
		return traded.headers.Clone(), nil
	case held != nil && !errors.Is(err, errAccessRefused) && time.Now().Before(held.expires):
		// The last trade still stands while the service cannot be asked.
		return held.headers.Clone(), nil
	}
	c.traded = nil
	return nil, err
}

// Keep trades the caller's credential as its session starts, and again each
// time the trade is due, until ctx ends or the credential is refused. A
// credential service may hold a caller's session only for as long as it is
// asked, and a session whose caller says nothing sends no request that would
// ask.
func (c *caller) Keep(ctx context.Context) {
	if c.service.access == "" {
		return
	}
	for {
		if _, err := c.shown(ctx); errors.Is(err, errAccessRefused) {
			return
		}
		wait := accessRetry
		c.trading.Lock()
		if c.traded != nil && time.Now().Before(c.traded.renew) {
			wait = time.Until(c.traded.renew)
		}
		c.trading.Unlock()
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

// trade asks the enclave's credential service what the model services are
// shown for a caller's credential.
func (c *caller) trade(ctx context.Context, own string) (*access, error) {
	ctx, cancel := context.WithTimeout(ctx, accessLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.service.access, strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", own)
	response, err := c.service.beside.Do(request)
	if err != nil {
		return nil, errors.New("the enclave's credential service could not be reached")
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		c.refused()
		return nil, errAccessRefused
	case response.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("the enclave's credential service returned HTTP %d", response.StatusCode)
	}
	var answer accessAnswer
	if err := json.NewDecoder(io.LimitReader(response.Body, maxAccessBytes)).Decode(&answer); err != nil {
		return nil, errAccessAnswer
	}
	if answer.Authorization == "" || !httpguts.ValidHeaderFieldValue(answer.Authorization) ||
		answer.ExpiresIn < 1 || answer.ExpiresIn > maxAccessSeconds || len(answer.Headers) > maxAccessHeaders {
		return nil, errAccessAnswer
	}
	headers := http.Header{"Authorization": {answer.Authorization}}
	for name, value := range answer.Headers {
		if !strings.HasPrefix(http.CanonicalHeaderKey(name), accessHeaderPrefix) || !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return nil, errAccessAnswer
		}
		headers.Set(name, value)
	}
	c.accepted()
	now, life := time.Now(), time.Duration(answer.ExpiresIn)*time.Second
	return &access{headers: headers, of: own, made: now, renew: now.Add(life / renewShare), expires: now.Add(life)}, nil
}

// aged reports that what a model service just refused was traded a while
// ago, and has it traded again before the caller's credential is taken for
// refused.
func (c *caller) aged() bool {
	c.trading.Lock()
	defer c.trading.Unlock()
	if c.traded == nil || time.Since(c.traded.made) < freshAccess {
		return false
	}
	c.traded = nil
	return true
}
