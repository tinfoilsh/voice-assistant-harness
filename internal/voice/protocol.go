// Package voice runs a spoken conversation: it sends a caller's speech to the
// recognizer, the words to the language model and the reply to the voice, and
// keeps the conversation as the caller heard it. Nothing a caller says or
// hears is logged or stored; a conversation lives in memory until its session
// ends.
package voice

import "encoding/json"

const (
	// InputSampleRate is the rate of the mono 16-bit PCM a client sends.
	InputSampleRate = 16000
	// OutputSampleRate is the rate of the mono 16-bit PCM a client plays.
	OutputSampleRate = 24000
)

// Events a client sends.
const (
	ClientSessionUpdate  = "session.update"
	ClientAudio          = "audio"
	ClientSegmentEnd     = "segment.end"
	ClientTurnEnd        = "turn.end"
	ClientText           = "text"
	ClientResponseCancel = "response.cancel"
	ClientPlayback       = "playback"
	ClientToolResult     = "tool.result"
)

// Events a session sends.
const (
	ServerSessionReady      = "session.ready"
	ServerSessionUpdated    = "session.updated"
	ServerRecognizer        = "recognizer"
	ServerDiarizer          = "diarizer"
	ServerTranscriptPartial = "transcript.partial"
	ServerTranscriptFinal   = "transcript.final"
	ServerTurnDropped       = "turn.dropped"
	ServerTurnPassed        = "turn.passed"
	ServerResponseStart     = "response.start"
	ServerResponseReasoning = "response.reasoning"
	ServerResponseText      = "response.text"
	ServerToolCall          = "tool.call"
	ServerAudio             = "audio"
	ServerAudioOnset        = "audio.onset"
	ServerAudioEnd          = "audio.end"
	ServerPlaybackStop      = "playback.stop"
	ServerResponseDone      = "response.done"
	ServerHistory           = "history"
	ServerNotice            = "notice"
	ServerError             = "error"
)

// How a reply ended.
const (
	StatusCompleted   = "completed"
	StatusInterrupted = "interrupted"
	StatusError       = "error"
)

// Message is one entry of a conversation, in the chat completions format.
type Message struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Config is what a client chooses for its session. A reply uses the
// configuration in place when it starts.
type Config struct {
	Instructions string `json:"instructions"`
	// Model answers; ReasoningEffort is sent to it as given, and left out
	// when empty.
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort"`
	// Transcriber is the realtime recognizer.
	Transcriber string `json:"transcriber"`
	// Voice settings: the speech model, one of its voices, and the playback
	// speed.
	SpeechModel string  `json:"speech_model"`
	Voice       string  `json:"voice"`
	Speed       float64 `json:"speed"`
	// Tools are function definitions in the chat completions format. The
	// client runs them and returns each result.
	Tools []json.RawMessage `json:"tools"`
	// Gate makes the assistant answer only the spoken turns meant for it:
	// GateModel judges each turn, and the assistant speaks from the
	// probability GateThreshold on. It reads the turn and the GateContext
	// lines said before it. Name is what people call the assistant.
	Gate          bool    `json:"gate"`
	GateModel     string  `json:"gate_model"`
	GateThreshold float64 `json:"gate_threshold"`
	GateContext   int     `json:"gate_context"`
	Name          string  `json:"name"`
	// Diarize tells the people who speak apart by their voices: each spoken
	// turn names its speakers, numbered in the order they were first heard.
	Diarize bool `json:"diarize"`
}

// ConfigUpdate changes the fields it names.
type ConfigUpdate struct {
	Instructions    *string            `json:"instructions,omitempty"`
	Model           *string            `json:"model,omitempty"`
	ReasoningEffort *string            `json:"reasoning_effort,omitempty"`
	Transcriber     *string            `json:"transcriber,omitempty"`
	SpeechModel     *string            `json:"speech_model,omitempty"`
	Voice           *string            `json:"voice,omitempty"`
	Speed           *float64           `json:"speed,omitempty"`
	Tools           *[]json.RawMessage `json:"tools,omitempty"`
	Gate            *bool              `json:"gate,omitempty"`
	GateModel       *string            `json:"gate_model,omitempty"`
	GateThreshold   *float64           `json:"gate_threshold,omitempty"`
	GateContext     *int               `json:"gate_context,omitempty"`
	Name            *string            `json:"name,omitempty"`
	Diarize         *bool              `json:"diarize,omitempty"`
	// Messages replaces the conversation so far, for a client that keeps it.
	Messages *[]Message `json:"messages,omitempty"`
}

// ClientEvent is one message from a client.
type ClientEvent struct {
	Type string `json:"type"`
	// session.update
	Session *ConfigUpdate `json:"session,omitempty"`
	// audio: speech of the segment under way, as InputSampleRate PCM.
	Audio []byte `json:"audio,omitempty"`
	// segment.end: Discard marks a sound that turned out not to be speech.
	Discard bool `json:"discard,omitempty"`
	// text: a typed turn.
	Text string `json:"text,omitempty"`
	// response.cancel and playback name a reply and how much of its audio
	// the client has played.
	Response      string `json:"response,omitempty"`
	PlayedSamples *int   `json:"played_samples,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Started       bool   `json:"started,omitempty"`
	Drained       bool   `json:"drained,omitempty"`
	Stopped       bool   `json:"stopped,omitempty"`
	// tool.result
	Call   string `json:"call,omitempty"`
	Output string `json:"output,omitempty"`
}

// ServerEvent is one message to a client. Each type sets the fields it needs.
type ServerEvent struct {
	Type     string  `json:"type"`
	Config   *Config `json:"config,omitempty"`
	Turn     int     `json:"turn,omitempty"`
	Response string  `json:"response,omitempty"`
	Text     string  `json:"text,omitempty"`
	Delta    string  `json:"delta,omitempty"`
	Source   string  `json:"source,omitempty"`
	Merged   bool    `json:"merged,omitempty"`
	// transcript.final: who spoke in the turn, the one who spoke most first.
	Speakers []int `json:"speakers,omitempty"`
	// audio: OutputSampleRate PCM and where it starts in the reply's audio.
	Audio       []byte `json:"audio,omitempty"`
	FirstSample *int   `json:"first_sample,omitempty"`
	// audio.onset: the first sample that is not silence. audio.end: the
	// reply's length.
	Sample  *int      `json:"sample,omitempty"`
	Samples *int      `json:"samples,omitempty"`
	Call    *ToolCall `json:"call,omitempty"`
	State   string    `json:"state,omitempty"`
	Scope   string    `json:"scope,omitempty"`
	Message string    `json:"message,omitempty"`
	Reason  string    `json:"reason,omitempty"`
	Done    *Summary  `json:"done,omitempty"`
	// response.start and turn.passed: how likely the gate found it that the
	// turn was meant for the assistant.
	Probability *float64 `json:"probability,omitempty"`
	// history: the conversation as the caller heard it.
	Messages []Message `json:"messages,omitempty"`
}

// Summary is how a reply ended and what of it the caller heard.
type Summary struct {
	Status        string `json:"status"`
	Reason        string `json:"reason"`
	TextGenerated string `json:"text_generated"`
	TextHeard     string `json:"text_heard"`
	HeardAll      bool   `json:"heard_all"`
	// HeardTextIsEstimate is set when a sentence was cut by its played
	// duration, which is not aligned to its words.
	HeardTextIsEstimate bool     `json:"heard_text_is_estimate"`
	PositionSource      string   `json:"position_source"`
	PlayedSamples       int      `json:"played_samples"`
	AudioSamples        int      `json:"audio_samples"`
	OnsetSample         *int     `json:"onset_sample"`
	ToolCalls           []string `json:"tool_calls"`
	Config              Config   `json:"config"`
	ReasoningTokens     int      `json:"reasoning_tokens"`
	// TimingsMS are milliseconds from the reply's start to each step.
	TimingsMS map[string]float64 `json:"timings_ms"`
	Speech    []SpeechTiming     `json:"speech"`
}

// SpeechTiming is one sentence's synthesis.
type SpeechTiming struct {
	Characters    int     `json:"characters"`
	RequestMS     float64 `json:"request_ms"`
	FirstPacketMS float64 `json:"first_packet_ms"`
	DoneMS        float64 `json:"done_ms"`
	SourceSamples int     `json:"source_samples"`
	Samples       int     `json:"samples"`
}
