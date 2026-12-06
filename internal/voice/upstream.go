package voice

import (
	"context"
	"encoding/json"
)

// Upstream is the model services a session uses, reached with its caller's
// credential.
type Upstream interface {
	// Transcribe opens a recognizer that lasts until it is closed. It calls
	// partial with the words of the segment under way as they are
	// recognized, and state when its connection changes.
	Transcribe(ctx context.Context, model string, partial func(delta string), state func(state, detail string)) Transcriber
	// Chat streams one model turn.
	Chat(ctx context.Context, request ChatRequest, delta func(ChatDelta)) (ChatResult, error)
	// Speak streams a sentence as OutputSampleRate PCM.
	Speak(ctx context.Context, request SpeechRequest, audio func(pcm []byte)) error
	// Decide returns how likely the answer to a yes-or-no question about a
	// text is yes.
	Decide(ctx context.Context, request DecisionRequest) (float64, error)
}

// Transcriber recognizes speech a segment at a time.
type Transcriber interface {
	// Append adds audio to the segment under way.
	Append(pcm []byte)
	// Commit ends the segment. The channel receives its transcript once.
	Commit() <-chan Transcript
	Close()
}

type Transcript struct {
	Text string
	Err  error
}

type ChatRequest struct {
	Model           string
	Messages        []Message
	Tools           []json.RawMessage
	ReasoningEffort string
	MaxTokens       int
}

type ChatDelta struct {
	Text      string
	Reasoning string
}

type ChatResult struct {
	ToolCalls       []ToolCall
	FinishReason    string
	ReasoningTokens int
}

type SpeechRequest struct {
	Model string
	Voice string
	Text  string
}

type DecisionRequest struct {
	Model    string
	Input    string
	Question string
}
