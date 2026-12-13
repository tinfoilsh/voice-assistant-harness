package channel_test

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tinfoilsh/voice-assistant-harness/internal/channel"
	"github.com/tinfoilsh/voice-assistant-harness/internal/channel/channeltest"
)

const (
	testWait  = 5 * time.Second
	testLimit = 1 << 20
)

// newKey writes a key as the enclave provides it and loads it.
func newKey(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "private_key.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	key, err := channel.LoadKey(path)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// peers are the two ends of a channel and the transports under them.
type peers struct {
	ctx     context.Context
	caller  *channeltest.Caller
	enclave *channel.Conn
	// toEnclave and atEnclave carry raw messages to the enclave's end and
	// take them from there.
	toEnclave, atEnclave channel.Transport
	// exchanges counts what was asked of the key's holder.
	exchanges int
}

// connect opens a channel between a caller that expects the key expected and
// an enclave that holds key.
func connect(t *testing.T, key *ecdh.PrivateKey, expected []byte) (*peers, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testWait)
	t.Cleanup(cancel)
	p := &peers{ctx: ctx}
	p.toEnclave, p.atEnclave = channeltest.Pipe()
	static := channel.Static{Public: key.PublicKey().Bytes(), Exchange: func(peer []byte) ([]byte, error) {
		p.exchanges++
		return channel.Exchange(key, peer)
	}}
	failed := make(chan error, 1)
	go func() {
		var err error
		p.enclave, err = channel.Accept(ctx, p.atEnclave, static, testLimit)
		if err != nil {
			// A transport closes when its channel fails.
			cancel()
		}
		failed <- err
	}()
	caller, err := channeltest.Call(ctx, p.toEnclave, expected)
	if err != nil {
		return nil, err
	}
	p.caller = caller
	return p, <-failed
}

func TestEventsCrossTheChannelWhole(t *testing.T) {
	key := newKey(t)
	p, err := connect(t, key, key.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	// The key's holder is asked once, for the handshake's exchange with the
	// static key. The session's own exchange is made without it.
	if p.exchanges != 1 {
		t.Fatalf("the key's holder was asked for %d exchanges", p.exchanges)
	}
	large := make([]byte, 3*channeltest.Piece+17)
	rand.Read(large)
	// An event does not end in the byte it is padded with.
	large[len(large)-1] = '}'
	for _, event := range [][]byte{[]byte(`{"type":"turn.end"}`), large, {}} {
		for _, size := range []int{1000, channeltest.Piece} {
			if err := p.caller.Write(p.ctx, event, size); err != nil {
				t.Fatal(err)
			}
			if got, err := p.enclave.Read(p.ctx); err != nil || !bytes.Equal(got, event) {
				t.Fatalf("an event of %d bytes arrived as %d bytes: %v", len(event), len(got), err)
			}
		}
		if err := p.enclave.Write(p.ctx, event); err != nil {
			t.Fatal(err)
		}
		if got, err := p.caller.Read(p.ctx); err != nil || !bytes.Equal(got, event) {
			t.Fatalf("an event of %d bytes came back as %d bytes: %v", len(event), len(got), err)
		}
	}
}

func TestMessageSizesDoNotFollowTheWords(t *testing.T) {
	key := newKey(t)
	p, err := connect(t, key, key.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	sizes := map[int]bool{}
	for _, word := range []string{" a", " the", " Canberra", " appointment"} {
		event := []byte(`{"type":"response.output_audio_transcript.delta","response_id":"resp_1","item_id":"item_2","delta":"` + word + `"}`)
		if err := p.enclave.Write(p.ctx, event); err != nil {
			t.Fatal(err)
		}
		if got, err := p.caller.Read(p.ctx); err != nil || !bytes.Equal(got, event) {
			t.Fatalf("the event arrived as %q: %v", got, err)
		}
		if len(p.caller.Sizes) != 1 {
			t.Fatalf("the event took %d messages", len(p.caller.Sizes))
		}
		sizes[p.caller.Sizes[0]] = true
	}
	if len(sizes) != 1 {
		t.Fatalf("words of different lengths gave messages of the sizes %v", sizes)
	}
	// An event keeps the spaces its JSON needs and loses only the padding.
	event := []byte(`{"delta":"  "}`)
	if err := p.enclave.Write(p.ctx, event); err != nil {
		t.Fatal(err)
	}
	if got, err := p.caller.Read(p.ctx); err != nil || !bytes.Equal(got, event) {
		t.Fatalf("the event arrived as %q: %v", got, err)
	}
}

func TestHandshakeFailsAgainstAnotherKey(t *testing.T) {
	key, other := newKey(t), newKey(t)
	if _, err := connect(t, key, other.PublicKey().Bytes()); err == nil {
		t.Fatal("a caller that expected another key completed the handshake")
	}
}

func TestChannelRefusesWhatItCannotOpen(t *testing.T) {
	key := newKey(t)
	for name, send := range map[string]func(p *peers){
		"a message that was not sealed": func(p *peers) {
			p.toEnclave.WriteMessage(p.ctx, bytes.Repeat([]byte{7}, 64))
		},
		"a message of another channel": func(p *peers) {
			other, err := connect(t, key, key.PublicKey().Bytes())
			if err != nil {
				t.Fatal(err)
			}
			other.caller.Send(other.ctx, channeltest.Last, []byte("{}"))
			sealed, _ := other.atEnclave.ReadMessage(other.ctx)
			p.toEnclave.WriteMessage(p.ctx, sealed)
		},
		"a message sent twice": func(p *peers) {
			p.caller.Send(p.ctx, channeltest.More, []byte("{"))
			sealed, _ := p.atEnclave.ReadMessage(p.ctx)
			p.toEnclave.WriteMessage(p.ctx, sealed)
			p.toEnclave.WriteMessage(p.ctx, sealed)
		},
		"an unknown flag": func(p *peers) { p.caller.Send(p.ctx, 2, []byte("x")) },
		"an event over the limit": func(p *peers) {
			for sent := 0; sent <= testLimit; sent += channeltest.Piece {
				p.caller.Send(p.ctx, channeltest.More, make([]byte, channeltest.Piece))
			}
		},
	} {
		p, err := connect(t, key, key.PublicKey().Bytes())
		if err != nil {
			t.Fatal(err)
		}
		send(p)
		if _, err := p.enclave.Read(p.ctx); !errors.Is(err, channel.ErrMessage) {
			t.Fatalf("%s: the channel answered %v", name, err)
		}
	}
}

func TestLoadKeyRefusesOtherKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key.pem")
	os.WriteFile(path, []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"), 0o600)
	if _, err := channel.LoadKey(path); err == nil {
		t.Fatal("a key that is not X25519 was loaded")
	}
}
