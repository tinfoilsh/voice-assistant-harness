// Package channel carries a session's events inside a Noise channel, keyed to
// an X25519 key that the enclave's attestation endorses. A caller that
// verified the attestation knows that only the enclave reads what it sends,
// whatever carries the messages in between.
//
// The protocol is the tinfoil-noise-v1 WebSocket subprotocol:
// Noise_NK_25519_ChaChaPoly_BLAKE2s, then transport messages that each hold a
// flag byte (0: more follows, 1: last) and a piece of one event. An event is
// JSON, padded with spaces so that the size of a message does not give away
// the length of a word in it.
package channel

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"slices"
	"sync"

	"github.com/flynn/noise"
)

const (
	// Subprotocol is the WebSocket subprotocol a caller offers.
	Subprotocol = "tinfoil-noise-v1"
	// MaxMessage is the longest message of the channel.
	MaxMessage = noise.MaxMsgLen

	prologue   = "tinfoil realtime session v1"
	tagBytes   = 16
	frameBytes = noise.MaxMsgLen - 1 - tagBytes
	frameMore  = 0
	frameLast  = 1
	// An event is padded to a multiple of padBlock bytes with padByte.
	padBlock = 256
	padByte  = ' '
)

// ErrMessage reports a message that is no part of the channel.
var ErrMessage = errors.New("malformed Noise message")

// Transport carries the channel's messages whole and in order.
type Transport interface {
	ReadMessage(ctx context.Context) ([]byte, error)
	WriteMessage(ctx context.Context, message []byte) error
}

// Static is the enclave's key as a handshake uses it: the public half and the
// one operation that takes the private half, which may be held elsewhere.
type Static struct {
	Public []byte
	// Exchange returns the X25519 secret shared with a peer's public key.
	Exchange func(peer []byte) ([]byte, error)
}

// LoadKey reads an X25519 private key in PKCS#8 PEM, the form of an attested
// key.
func LoadKey(path string) (*ecdh.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, errors.New("the session key is not a PEM private key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	private, isECDH := parsed.(*ecdh.PrivateKey)
	if err != nil || !isECDH || private.Curve() != ecdh.X25519() {
		return nil, errors.New("the session key must be an X25519 private key")
	}
	return private, nil
}

// Exchange is Static.Exchange for a key held here.
func Exchange(key *ecdh.PrivateKey, peer []byte) ([]byte, error) {
	public, err := ecdh.X25519().NewPublicKey(peer)
	if err != nil {
		return nil, err
	}
	return key.ECDH(public)
}

// delegated has Static.Exchange do the static key's part of a handshake. The
// handshake is given the public key in the private key's place, and an
// exchange that names it goes to Static.Exchange.
type delegated struct {
	noise.DHFunc
	static Static
}

func (d delegated) DH(private, public []byte) ([]byte, error) {
	if bytes.Equal(private, d.static.Public) {
		return d.static.Exchange(public)
	}
	return d.DHFunc.DH(private, public)
}

// Conn is one caller's channel.
type Conn struct {
	transport     Transport
	send, receive *noise.CipherState
	// limit bounds an event.
	limit   int
	writing sync.Mutex
}

// Accept answers a caller's handshake. Events longer than limit bytes are
// refused.
func Accept(ctx context.Context, transport Transport, static Static, limit int) (*Conn, error) {
	handshake, err := noise.NewHandshakeState(noise.Config{
		CipherSuite:   noise.NewCipherSuite(delegated{noise.DH25519, static}, noise.CipherChaChaPoly, noise.HashBLAKE2s),
		Pattern:       noise.HandshakeNK,
		Prologue:      []byte(prologue),
		StaticKeypair: noise.DHKey{Private: static.Public, Public: static.Public},
	})
	if err != nil {
		return nil, err
	}
	message, err := transport.ReadMessage(ctx)
	if err != nil {
		return nil, err
	}
	if _, _, _, err := handshake.ReadMessage(nil, message); err != nil {
		return nil, err
	}
	reply, receive, send, err := handshake.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err := transport.WriteMessage(ctx, reply); err != nil {
		return nil, err
	}
	return &Conn{transport: transport, send: send, receive: receive, limit: limit}, nil
}

// Read returns the next event, without its padding.
func (c *Conn) Read(ctx context.Context) ([]byte, error) {
	var event []byte
	for {
		message, err := c.transport.ReadMessage(ctx)
		if err != nil {
			return nil, err
		}
		frame, err := c.receive.Decrypt(nil, nil, message)
		if err != nil || len(frame) == 0 || frame[0] > frameLast {
			return nil, ErrMessage
		}
		if len(event)+len(frame)-1 > c.limit {
			return nil, ErrMessage
		}
		event = append(event, frame[1:]...)
		if frame[0] == frameLast {
			return bytes.TrimRight(event, string(padByte)), nil
		}
	}
}

// padded returns event with the padding that brings it to a whole number of
// blocks.
func padded(event []byte) []byte {
	short := (padBlock - len(event)%padBlock) % padBlock
	return append(slices.Clip(event), bytes.Repeat([]byte{padByte}, short)...)
}

// Write sends one event, padded, in as many transport messages as it needs.
func (c *Conn) Write(ctx context.Context, event []byte) error {
	event = padded(event)
	c.writing.Lock()
	defer c.writing.Unlock()
	for {
		size := min(len(event), frameBytes)
		frame := make([]byte, 1, 1+size)
		if size == len(event) {
			frame[0] = frameLast
		}
		message, err := c.send.Encrypt(nil, nil, append(frame, event[:size]...))
		if err != nil {
			return err
		}
		if err := c.transport.WriteMessage(ctx, message); err != nil {
			return err
		}
		if frame[0] == frameLast {
			return nil
		}
		event = event[size:]
	}
}
