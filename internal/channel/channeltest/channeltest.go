// Package channeltest is the calling end of a channel for tests, written
// apart from the end it tests.
package channeltest

import (
	"bytes"
	"context"
	"errors"

	"github.com/coder/websocket"
	"github.com/flynn/noise"

	"github.com/tinfoilsh/voice-assistant-harness/internal/channel"
)

const (
	prologue = "tinfoil realtime session v1"
	// Piece is the most a caller puts in one message.
	Piece = noise.MaxMsgLen - 1 - 16
	// More and Last are the flags of a message.
	More byte = 0
	Last byte = 1
)

// Caller is a caller's end of a channel.
type Caller struct {
	transport     channel.Transport
	send, receive *noise.CipherState
	// Sizes holds the lengths of the messages of the event read last.
	Sizes []int
}

// Call opens a channel to the enclave whose key is public.
func Call(ctx context.Context, transport channel.Transport, public []byte) (*Caller, error) {
	handshake, err := noise.NewHandshakeState(noise.Config{
		CipherSuite: noise.NewCipherSuite(noise.DH25519, noise.CipherChaChaPoly, noise.HashBLAKE2s),
		Pattern:     noise.HandshakeNK,
		Initiator:   true,
		Prologue:    []byte(prologue),
		PeerStatic:  public,
	})
	if err != nil {
		return nil, err
	}
	first, _, _, err := handshake.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := transport.WriteMessage(ctx, first); err != nil {
		return nil, err
	}
	reply, err := transport.ReadMessage(ctx)
	if err != nil {
		return nil, err
	}
	_, send, receive, err := handshake.ReadMessage(nil, reply)
	if err != nil {
		return nil, err
	}
	return &Caller{transport: transport, send: send, receive: receive}, nil
}

// Send seals one message with the flag it is given.
func (c *Caller) Send(ctx context.Context, flag byte, piece []byte) error {
	message, err := c.send.Encrypt(nil, nil, append([]byte{flag}, piece...))
	if err != nil {
		return err
	}
	return c.transport.WriteMessage(ctx, message)
}

// Write sends an event in pieces of at most size bytes.
func (c *Caller) Write(ctx context.Context, event []byte, size int) error {
	for len(event) > size {
		if err := c.Send(ctx, More, event[:size]); err != nil {
			return err
		}
		event = event[size:]
	}
	return c.Send(ctx, Last, event)
}

// Read returns the next event, without its padding. Sizes holds the lengths
// of the messages that carried it.
func (c *Caller) Read(ctx context.Context) ([]byte, error) {
	var event []byte
	c.Sizes = nil
	for {
		message, err := c.transport.ReadMessage(ctx)
		if err != nil {
			return nil, err
		}
		c.Sizes = append(c.Sizes, len(message))
		frame, err := c.receive.Decrypt(nil, nil, message)
		if err != nil {
			return nil, err
		}
		event = append(event, frame[1:]...)
		if frame[0] == Last {
			return bytes.TrimRight(event, " "), nil
		}
	}
}

// Socket is a WebSocket as a channel's transport.
type Socket struct {
	Conn *websocket.Conn
}

func (s Socket) ReadMessage(ctx context.Context) ([]byte, error) {
	kind, message, err := s.Conn.Read(ctx)
	if err == nil && kind != websocket.MessageBinary {
		err = errors.New("the message is not binary")
	}
	return message, err
}

func (s Socket) WriteMessage(ctx context.Context, message []byte) error {
	return s.Conn.Write(ctx, websocket.MessageBinary, message)
}

type pipe struct {
	in  <-chan []byte
	out chan<- []byte
}

// Pipe returns two transports joined in memory.
func Pipe() (channel.Transport, channel.Transport) {
	one, other := make(chan []byte, 256), make(chan []byte, 256)
	return pipe{in: one, out: other}, pipe{in: other, out: one}
}

func (p pipe) ReadMessage(ctx context.Context) ([]byte, error) {
	select {
	case message := <-p.in:
		return message, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p pipe) WriteMessage(ctx context.Context, message []byte) error {
	select {
	case p.out <- message:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
