// Package worker serves one caller. The enclave runs each session in a worker
// process of its own, so a caller's speech, conversation and credential are
// in no process that serves someone else, and they are gone when the session
// ends and the process with it.
//
// A worker is the enclave's end of its caller's channel: the front process
// passes it the channel's messages without the means to read them.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tinfoilsh/voice-assistant-harness/internal/channel"
	"github.com/tinfoilsh/voice-assistant-harness/internal/confine"
	"github.com/tinfoilsh/voice-assistant-harness/internal/link"
	"github.com/tinfoilsh/voice-assistant-harness/internal/upstream"
	"github.com/tinfoilsh/voice-assistant-harness/internal/voice"
)

const (
	// maxEventBytes bounds one event. A conversation a caller supplies is
	// the largest of them.
	maxEventBytes = 8 << 20
	// maxQueuedBytes bounds the events held for a caller that is not reading.
	maxQueuedBytes = 4 << 20
	// StartLimit is how long a caller has to open its session once its
	// first message has come.
	StartLimit = 10 * time.Second
	// AttestLimit is how long verifying the inference router may take.
	AttestLimit = time.Minute
	// linkDescriptor is where a worker process finds its link to the front.
	linkDescriptor = 3

	bearer = "Bearer "
)

var (
	errSlowCaller = errors.New("the client stopped reading")
	errRefused    = errors.New("the model services refused the credential")
	errPacket     = errors.New("unexpected packet from the front")
)

// Services gives the model services as one caller uses them. credential
// returns the caller's current Authorization header, and refused is called
// when a service turns it down.
type Services func(credential func() string, refused func()) voice.Upstream

// clientEvent is a caller's event with the part that only the worker reads.
type clientEvent struct {
	voice.ClientEvent
	// Credential authorizes the caller with the model services. The first
	// event carries one unless the caller's request did, and a later
	// session.update replaces it.
	Credential string `json:"credential,omitempty"`
}

// Run confines the process, verifies the inference router and serves the
// caller the front sends over the inherited link. diarizers, when not empty,
// names the hosts of the enclaves that serve diarization, separated by commas.
func Run(ctx context.Context, router string, public []byte, diarizers string) error {
	if err := confine.Worker(); err != nil {
		return fmt.Errorf("confine the worker: %w", err)
	}
	front, err := link.Open(os.NewFile(linkDescriptor, "link"))
	if err != nil {
		return err
	}
	attesting, cancel := context.WithTimeout(ctx, AttestLimit)
	service, err := upstream.Attest(attesting, router)
	cancel()
	if err != nil {
		return fmt.Errorf("verify the inference router: %w", err)
	}
	if diarizers != "" {
		service.WithDiarizers(strings.Split(diarizers, ",")...)
	}
	if err := front.Send(link.Ready, nil); err != nil {
		return err
	}
	return Serve(ctx, front, public, service.For)
}

// caller is the link as the transport of the caller's channel.
type caller struct {
	link *link.Link
	// arrived is called once, when the caller's first packet comes.
	arrived func()
	once    sync.Once
	// credential is the caller's Authorization header.
	credential atomic.Pointer[string]
}

func (c *caller) next() (byte, []byte, error) {
	kind, payload, err := c.link.Receive()
	if err == nil {
		c.once.Do(c.arrived)
	}
	return kind, payload, err
}

func (c *caller) ReadMessage(context.Context) ([]byte, error) {
	for {
		kind, payload, err := c.next()
		if err != nil {
			return nil, err
		}
		switch kind {
		case link.Message:
			return payload, nil
		case link.Credential:
			header := string(payload)
			c.credential.Store(&header)
		default:
			return nil, errPacket
		}
	}
}

func (c *caller) WriteMessage(_ context.Context, message []byte) error {
	return c.link.Send(link.Message, message)
}

// exchange has the front, which holds the enclave's key, do its part of the
// handshake. The worker's own part keeps the session's keys from the front.
func (c *caller) exchange(peer []byte) ([]byte, error) {
	if err := c.link.Send(link.Exchange, peer); err != nil {
		return nil, err
	}
	kind, secret, err := c.next()
	if err != nil {
		return nil, err
	}
	if kind != link.Exchange {
		return nil, errPacket
	}
	return secret, nil
}

// Serve runs one caller's session over the link and returns when it is over.
// public is the enclave's key as the caller verified it.
func Serve(ctx context.Context, front *link.Link, public []byte, services Services) error {
	defer front.Close()
	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)

	from := &caller{link: front}
	var start *time.Timer
	from.arrived = func() { start = time.AfterFunc(StartLimit, func() { front.Close() }) }
	conn, err := channel.Accept(ctx, from, channel.Static{Public: public, Exchange: from.exchange}, maxEventBytes)
	if err != nil {
		return err
	}
	// refuse tells the caller why its session is over.
	refuse := func(message string) error {
		closing, _ := json.Marshal(voice.ServerEvent{Type: voice.ServerError,
			Error: &voice.Error{Type: voice.ErrorInvalidRequest, Code: voice.CodeSessionEnded, Message: message}})
		return conn.Write(ctx, closing)
	}
	data, err := conn.Read(ctx)
	if err != nil {
		return err
	}
	var first clientEvent
	if json.Unmarshal(data, &first) != nil || first.Type != voice.ClientSessionUpdate {
		return refuse("the first event must be " + voice.ClientSessionUpdate)
	}
	from.accept(first.Credential)
	if from.credential.Load() == nil {
		return refuse("the first event must carry a credential")
	}

	out := newQueue(maxQueuedBytes)
	emit := func(event voice.ServerEvent) {
		data, err := json.Marshal(event)
		if err != nil {
			return
		}
		if !out.put(data) {
			end(errSlowCaller)
		}
	}
	model := services(func() string { return *from.credential.Load() }, func() { end(errRefused) })
	session := voice.NewSession(ctx, model, emit)
	if err := session.Start(first.Session); err != nil {
		return refuse(err.Error())
	}
	defer session.Close()
	start.Stop()

	go func() {
		for {
			data, err := conn.Read(ctx)
			if err != nil {
				end(nil)
				return
			}
			var event clientEvent
			if json.Unmarshal(data, &event) != nil {
				emit(voice.ServerEvent{Type: voice.ServerError,
					Error: &voice.Error{Type: voice.ErrorInvalidRequest, Code: voice.CodeInvalidEvent, Message: "an event must be a JSON object"}})
				continue
			}
			from.accept(event.Credential)
			if event.Type == voice.ClientSessionUpdate && len(event.Session) == 0 {
				continue
			}
			session.Handle(event.ClientEvent)
		}
	}()
	for {
		select {
		case <-out.ready:
			for _, event := range out.take() {
				if conn.Write(ctx, event) != nil {
					return nil
				}
			}
		case <-ctx.Done():
			if reason := context.Cause(ctx); reason == errSlowCaller || reason == errRefused {
				return refuse(reason.Error())
			}
			return nil
		}
	}
}

// accept takes a credential a caller sent in its channel.
func (c *caller) accept(credential string) {
	if credential == "" {
		return
	}
	header := bearer + credential
	c.credential.Store(&header)
}
