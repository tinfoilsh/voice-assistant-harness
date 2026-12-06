package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/tinfoilsh/confidential-voice-harness/internal/voice"
)

const (
	speechPath      = "/v1/audio/speech"
	speechMediaType = "audio/pcm"
	// speechIdle is how long a voice may stay silent mid-sentence.
	speechIdle     = 30 * time.Second
	speechReadSize = 16 << 10
)

type speechBody struct {
	Model          string `json:"model"`
	Input          string `json:"input"`
	Voice          string `json:"voice"`
	ResponseFormat string `json:"response_format"`
	StreamFormat   string `json:"stream_format"`
}

// Speak streams a sentence as mono 16-bit PCM. Each call of audio receives
// whole samples in a buffer of its own.
func (c *caller) Speak(ctx context.Context, request voice.SpeechRequest, audio func(pcm []byte)) error {
	payload, err := json.Marshal(speechBody{Model: request.Model, Input: request.Text, Voice: request.Voice, ResponseFormat: "pcm", StreamFormat: "audio"})
	if err != nil {
		return err
	}
	ctx, watch, done := watchIdle(ctx, speechIdle)
	defer done()
	response, err := c.post(ctx, speechPath, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("the voice could not be reached: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return refusal("the voice", response)
	}
	if media, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type")); media != speechMediaType {
		return fmt.Errorf("the voice answered with %q instead of %s", media, speechMediaType)
	}
	// A sample split across two reads waits here for its second byte.
	var carry []byte
	for {
		buffer := make([]byte, speechReadSize)
		held := copy(buffer, carry)
		read, err := response.Body.Read(buffer[held:])
		watch.touch()
		whole := (held + read) / 2 * 2
		carry = append(carry[:0], buffer[whole:held+read]...)
		if whole > 0 {
			audio(buffer[:whole])
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("the voice was cut off: %w", err)
		}
	}
}
