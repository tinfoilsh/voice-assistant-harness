package voice

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/tinfoilsh/voice-assistant-harness/internal/speech"
)

const (
	DefaultModel           = "deepseek-v4-1-flash"
	DefaultReasoningEffort = "none"
	DefaultTranscriber     = "voxtral-mini-4b-realtime"
	DefaultSpeechModel     = "qwen3-tts"
	DefaultSpeed           = 1.0
	DefaultGateModel       = "decision-medium"
	DefaultGateThreshold   = 0.5
	DefaultGateContext     = 8
	DefaultName            = "Kevin"
	DefaultInstructions    = "You are a helpful voice assistant in a spoken conversation. Your words are converted to speech, " +
		"so answer in plain spoken language without Markdown, lists, emoji, or symbols. Keep answers to one " +
		"to three short sentences unless the user asks for more. The user's words come from speech " +
		"recognition and may contain small errors; infer the intended meaning. A reply of yours that ends " +
		"with an ellipsis in the history was cut off by the user at that point. Use the provided tools " +
		"when they are needed, and never guess their results."

	// reasoningOff is the effort that switches a model's thinking off.
	reasoningOff = "none"

	maxNameBytes         = 64
	maxInstructionsBytes = 256 << 10
	maxTools             = 64
	maxMessages          = 4096
	maxGateContext       = 100
	// MaxTextRunes bounds a typed turn.
	MaxTextRunes = 2000
)

// defaultVoices is the voice a speech model uses when its client names none.
var defaultVoices = map[string]string{
	"qwen3-tts":   "serena",
	"voxtral-tts": "neutral_female",
}

func DefaultConfig() Config {
	return Config{
		Instructions:    DefaultInstructions,
		Model:           DefaultModel,
		ReasoningEffort: DefaultReasoningEffort,
		Transcriber:     DefaultTranscriber,
		SpeechModel:     DefaultSpeechModel,
		Voice:           defaultVoices[DefaultSpeechModel],
		Speed:           DefaultSpeed,
		Tools:           []json.RawMessage{},
		GateModel:       DefaultGateModel,
		GateThreshold:   DefaultGateThreshold,
		GateContext:     DefaultGateContext,
		Name:            DefaultName,
	}
}

// with returns the configuration an update makes, or why it is refused.
func (c Config) with(u *ConfigUpdate) (Config, error) {
	if u == nil {
		return c, nil
	}
	if u.Instructions != nil {
		if len(*u.Instructions) > maxInstructionsBytes {
			return c, fmt.Errorf("instructions are longer than %d bytes", maxInstructionsBytes)
		}
		c.Instructions = *u.Instructions
	}
	for _, name := range []struct {
		field string
		value *string
		into  *string
		empty bool
	}{
		{"model", u.Model, &c.Model, false},
		{"reasoning_effort", u.ReasoningEffort, &c.ReasoningEffort, true},
		{"transcriber", u.Transcriber, &c.Transcriber, false},
		{"speech_model", u.SpeechModel, &c.SpeechModel, false},
		{"voice", u.Voice, &c.Voice, false},
		{"gate_model", u.GateModel, &c.GateModel, false},
		{"name", u.Name, &c.Name, false},
	} {
		if name.value == nil {
			continue
		}
		if len(*name.value) > maxNameBytes || !utf8.ValidString(*name.value) || (*name.value == "" && !name.empty) {
			return c, fmt.Errorf("%s must be a name of at most %d bytes", name.field, maxNameBytes)
		}
		*name.into = *name.value
	}
	if u.SpeechModel != nil && u.Voice == nil {
		if voice, known := defaultVoices[c.SpeechModel]; known {
			c.Voice = voice
		}
	}
	if u.Speed != nil {
		if !speech.ValidSpeed(*u.Speed) {
			return c, fmt.Errorf("speed must be from %v to %v", speech.MinSpeed, speech.MaxSpeed)
		}
		c.Speed = *u.Speed
	}
	if u.Gate != nil {
		c.Gate = *u.Gate
	}
	if u.Diarize != nil {
		c.Diarize = *u.Diarize
	}
	if u.GateThreshold != nil {
		if !(*u.GateThreshold > 0 && *u.GateThreshold <= 1) {
			return c, fmt.Errorf("gate_threshold must be above 0 and at most 1")
		}
		c.GateThreshold = *u.GateThreshold
	}
	if u.GateContext != nil {
		if *u.GateContext < 0 || *u.GateContext > maxGateContext {
			return c, fmt.Errorf("gate_context must be from 0 to %d lines", maxGateContext)
		}
		c.GateContext = *u.GateContext
	}
	if u.Tools != nil {
		if len(*u.Tools) > maxTools {
			return c, fmt.Errorf("at most %d tools", maxTools)
		}
		for _, tool := range *u.Tools {
			var definition map[string]json.RawMessage
			if json.Unmarshal(tool, &definition) != nil {
				return c, fmt.Errorf("each tool must be a JSON object")
			}
		}
		c.Tools = append([]json.RawMessage{}, *u.Tools...)
	}
	return c, nil
}

// validMessages reports why a conversation a client supplies is refused.
func validMessages(messages []Message) error {
	if len(messages) > maxMessages {
		return fmt.Errorf("at most %d messages", maxMessages)
	}
	for _, message := range messages {
		switch message.Role {
		case "user", "assistant", "tool":
		default:
			return fmt.Errorf("a message's role must be user, assistant or tool")
		}
	}
	return nil
}
